package auth

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOAuthRefreshSequentialMultiRoundRotation(t *testing.T) {
	store := NewOAuthStore()
	manager, clientID := newOAuthFrameworkTestManager(t, store)
	ctx := oauthFrameworkTestContext(clientID, frameworkTestResource)

	gen1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	gen2 := refreshWithFramework(t, manager, clientID, ctx, gen1.Refresh)
	gen3 := refreshWithFramework(t, manager, clientID, ctx, gen2.Refresh)
	gen4 := refreshWithFramework(t, manager, clientID, ctx, gen3.Refresh)

	if _, err := manager.LoadAccessToken(ctx, gen4.Access); err != nil {
		t.Fatalf("latest gen4 access token rejected: %v", err)
	}
	if _, err := manager.LoadAccessToken(ctx, gen3.Access); err != nil {
		t.Fatalf("previous gen3 access token rejected within grace window: %v", err)
	}
	if _, err := manager.LoadAccessToken(ctx, gen2.Access); err == nil {
		t.Fatal("gen2 access token older than previous generation remained active")
	}
	if _, err := manager.LoadAccessToken(ctx, gen1.Access); err == nil {
		t.Fatal("gen1 access token older than previous generation remained active")
	}

	claims, ok := store.verifyRefreshToken(gen4.Refresh)
	if !ok || claims.Generation != 4 {
		t.Fatalf("gen4 claims = (%#v, %v), want generation 4", claims, ok)
	}
	store.mu.Lock()
	grant := store.grants[claims.GrantID]
	store.mu.Unlock()
	if grant.CurrentGeneration != 4 || grant.RefreshGraceUsedCount != 0 || grant.Revoked {
		t.Fatalf("unexpected grant state after normal rotations: %#v", grant)
	}
}

func TestOAuthPreviousAccessGraceWindowAndOriginalTTLCap(t *testing.T) {
	var logs bytes.Buffer
	previousLogger := slog.Default()
	defer slog.SetDefault(previousLogger)
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))

	store := NewOAuthStore()
	manager, clientID := newOAuthFrameworkTestManager(t, store)
	ctx := oauthFrameworkTestContext(clientID, frameworkTestResource)

	// 1. 正常轮换后，模拟轮换已过去 5 秒：上一代 access_token 在 60s 宽限期内放行。
	gen1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	gen2 := refreshWithFramework(t, manager, clientID, ctx, gen1.Refresh)
	claims, ok := store.verifyRefreshToken(gen2.Refresh)
	if !ok {
		t.Fatal("verifyRefreshToken(gen2) failed")
	}

	now := time.Now().Unix()
	store.mu.Lock()
	grant := store.grants[claims.GrantID]
	if grant.PreviousAccessTokenHash == "" || grant.PreviousAccessGeneration != 1 {
		store.mu.Unlock()
		t.Fatalf("missing previous access grace metadata: %#v", grant)
	}
	grant.RefreshIssuedAt = now - 5
	grant.PreviousAccessGraceUntil = now + 55
	store.grants[claims.GrantID] = grant
	store.mu.Unlock()

	if _, err := manager.LoadAccessToken(ctx, gen1.Access); err != nil {
		t.Fatalf("previous access token rejected at +5s: %v", err)
	}
	if _, err := manager.LoadAccessToken(ctx, gen2.Access); err != nil {
		t.Fatalf("current access token rejected: %v", err)
	}

	// 2. 超过 60s 宽限期（模拟 +61s）：上一代 access_token 被拒绝，当前代仍有效。
	store.mu.Lock()
	grant = store.grants[claims.GrantID]
	grant.PreviousAccessGraceUntil = now - 1
	store.grants[claims.GrantID] = grant
	store.mu.Unlock()

	if _, err := manager.LoadAccessToken(ctx, gen1.Access); err == nil {
		t.Fatal("previous access token accepted after grace window expired")
	}
	if _, err := manager.LoadAccessToken(ctx, gen2.Access); err != nil {
		t.Fatalf("current access token rejected after previous grace expired: %v", err)
	}

	// 3. 原 access_token 剩余 TTL 短于 60s（例如仅剩 10s）：宽限截止时间绝不超过原过期时间。
	shortGen1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	shortClaims, ok := store.verifyRefreshToken(shortGen1.Refresh)
	if !ok {
		t.Fatal("verifyRefreshToken(shortGen1) failed")
	}
	shortOrigExp := time.Now().Unix() + 10
	store.mu.Lock()
	shortGrant := store.grants[shortClaims.GrantID]
	shortGrant.AccessExpiresAt = shortOrigExp
	store.grants[shortClaims.GrantID] = shortGrant
	store.mu.Unlock()

	shortGen2 := refreshWithFramework(t, manager, clientID, ctx, shortGen1.Refresh)
	store.mu.Lock()
	shortGrant = store.grants[shortClaims.GrantID]
	store.mu.Unlock()
	if shortGrant.PreviousAccessGraceUntil > shortOrigExp {
		t.Fatalf("PreviousAccessGraceUntil = %d exceeded original AccessExpiresAt = %d",
			shortGrant.PreviousAccessGraceUntil, shortOrigExp)
	}
	if _, err := manager.LoadAccessToken(ctx, shortGen1.Access); err != nil {
		t.Fatalf("previous access token rejected before original TTL: %v", err)
	}

	// 4. 显式撤销（哪怕拿宽限期旧 access_token 发起撤销）会立刻失效当前代与上一代。
	if err := store.RemoveByAccess(ctx, shortGen1.Access); err != nil {
		t.Fatalf("RemoveByAccess(previous grace access) error = %v", err)
	}
	if _, err := manager.LoadAccessToken(ctx, shortGen1.Access); err == nil {
		t.Fatal("previous access token remained active after revocation")
	}
	if _, err := manager.LoadAccessToken(ctx, shortGen2.Access); err == nil {
		t.Fatal("current access token remained active after revocation")
	}

	rawLogs := logs.String()
	for _, secret := range []string{gen1.Access, gen2.Access, shortGen1.Access, shortGen2.Access, clientID} {
		if strings.Contains(rawLogs, secret) {
			t.Fatalf("access grace logs leaked secret %q:\n%s", secret, rawLogs)
		}
	}
	records := parseAuthLogRecords(t, rawLogs)
	if !hasAuthLogReason(records, "previous_access_grace_accepted") {
		t.Fatalf("missing previous_access_grace_accepted log:\n%s", rawLogs)
	}
	if !hasAuthLogReason(records, "previous_access_grace_expired") {
		t.Fatalf("missing previous_access_grace_expired log:\n%s", rawLogs)
	}
}

func TestOAuthRefreshGraceWindowAcceptsPreviousGenerationOnceAndBlocksChaining(t *testing.T) {
	var logs bytes.Buffer
	previousLogger := slog.Default()
	defer slog.SetDefault(previousLogger)
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))

	store := NewOAuthStore()
	manager, clientID := newOAuthFrameworkTestManager(t, store)
	ctx := oauthFrameworkTestContext(clientID, frameworkTestResource)

	// 1. 正常轮换 gen1 -> gen2，模拟过去 5 秒后断包重试提交 gen1（N-1）：应宽限放行并推进到 gen3。
	gen1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	gen2 := refreshWithFramework(t, manager, clientID, ctx, gen1.Refresh)
	claims2, ok := store.verifyRefreshToken(gen2.Refresh)
	if !ok {
		t.Fatal("verifyRefreshToken(gen2) failed")
	}
	store.mu.Lock()
	grant := store.grants[claims2.GrantID]
	grant.RefreshIssuedAt = time.Now().Add(-5 * time.Second).Unix()
	grant.LastRotatedAtMs = time.Now().Add(-5 * time.Second).UnixMilli()
	store.grants[claims2.GrantID] = grant
	store.mu.Unlock()

	gen3 := refreshWithFramework(t, manager, clientID, ctx, gen1.Refresh)
	claims3, ok := store.verifyRefreshToken(gen3.Refresh)
	if !ok || claims3.Generation != 3 {
		t.Fatalf("grace refresh claims = (%#v, %v), want generation 3", claims3, ok)
	}
	if _, err := manager.LoadAccessToken(ctx, gen3.Access); err != nil {
		t.Fatalf("gen3 access token rejected: %v", err)
	}
	if _, err := manager.LoadAccessToken(ctx, gen2.Access); err != nil {
		t.Fatalf("gen2 access token rejected within grace window: %v", err)
	}

	// 2. 同一宽限周期内继续拿 gen2 试图链式再次触发宽限：超出配额上限，必须立即吊销整条 Grant。
	if _, err := manager.RefreshAccessToken(ctx, refreshRequest(gen2.Refresh, clientID, frameworkTestResource)); err == nil {
		t.Fatal("chained N-1 refresh grace succeeded after max grace uses were already consumed")
	}
	if _, err := manager.LoadAccessToken(ctx, gen3.Access); err == nil {
		t.Fatal("current gen3 access remained active after grace threshold replay revocation")
	}
	if _, err := manager.LoadAccessToken(ctx, gen2.Access); err == nil {
		t.Fatal("previous gen2 access remained active after grace threshold replay revocation")
	}

	// 3. 另起一条 Grant 验证：宽限收敛后只要客户端切到最新 gen3 完成一次正常刷新到 gen4，宽限配额自动重置。
	recover1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	_ = refreshWithFramework(t, manager, clientID, ctx, recover1.Refresh)
	recover3 := refreshWithFramework(t, manager, clientID, ctx, recover1.Refresh) // 宽限收敛到 gen3
	recover4 := refreshWithFramework(t, manager, clientID, ctx, recover3.Refresh) // 正常刷新到 gen4，重置配额
	recover5 := refreshWithFramework(t, manager, clientID, ctx, recover3.Refresh) // 新周期内再次允许 1 次 N-1 宽限
	claims5, ok := store.verifyRefreshToken(recover5.Refresh)
	if !ok || claims5.Generation != 5 {
		t.Fatalf("recovered grace refresh claims = (%#v, %v), want generation 5", claims5, ok)
	}
	if _, err := manager.LoadAccessToken(ctx, recover4.Access); err != nil {
		t.Fatalf("recover4 grace access rejected: %v", err)
	}
	if _, err := manager.LoadAccessToken(ctx, recover5.Access); err != nil {
		t.Fatalf("recover5 current access rejected: %v", err)
	}

	rawLogs := logs.String()
	for _, secret := range []string{gen1.Refresh, gen2.Refresh, gen3.Refresh, recover1.Refresh, recover3.Refresh, recover4.Refresh, recover5.Refresh} {
		if strings.Contains(rawLogs, secret) {
			t.Fatalf("refresh grace logs leaked token %q:\n%s", secret, rawLogs)
		}
	}
	records := parseAuthLogRecords(t, rawLogs)
	graceRecord := findAuthLogRecord(records, "OAuth refresh token accepted in grace window", "refresh_grace_accepted")
	if graceRecord == nil {
		t.Fatalf("missing refresh_grace_accepted record:\n%s", rawLogs)
	}
	elapsedMs, ok := graceRecord["elapsed_since_rotation_ms"].(float64)
	if !ok || elapsedMs < 4000 || elapsedMs > 10000 {
		t.Fatalf("unexpected elapsed_since_rotation_ms = %#v", graceRecord["elapsed_since_rotation_ms"])
	}
	if !hasAuthLogReason(records, "refresh_replay_revoked") {
		t.Fatalf("missing refresh_replay_revoked record:\n%s", rawLogs)
	}
}

func TestOAuthRefreshGraceExpiredRevokesGrantAndAllAccessTokens(t *testing.T) {
	var logs bytes.Buffer
	previousLogger := slog.Default()
	defer slog.SetDefault(previousLogger)
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))

	store := NewOAuthStore()
	manager, clientID := newOAuthFrameworkTestManager(t, store)
	ctx := oauthFrameworkTestContext(clientID, frameworkTestResource)

	gen1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	gen2 := refreshWithFramework(t, manager, clientID, ctx, gen1.Refresh)
	claims2, ok := store.verifyRefreshToken(gen2.Refresh)
	if !ok {
		t.Fatal("verifyRefreshToken(gen2) failed")
	}

	// 模拟距离上次轮换已过去 31 秒（超过 30s 刷新宽限，但 gen1 access 仍在 60s 宽限期内）。
	store.mu.Lock()
	grant := store.grants[claims2.GrantID]
	grant.RefreshIssuedAt = time.Now().Add(-31 * time.Second).Unix()
	grant.LastRotatedAtMs = time.Now().Add(-31 * time.Second).UnixMilli()
	store.grants[claims2.GrantID] = grant
	store.mu.Unlock()

	if _, err := manager.RefreshAccessToken(ctx, refreshRequest(gen1.Refresh, clientID, frameworkTestResource)); err == nil {
		t.Fatal("N-1 refresh token accepted after 30s grace window expired")
	}
	if _, err := manager.RefreshAccessToken(ctx, refreshRequest(gen2.Refresh, clientID, frameworkTestResource)); err == nil {
		t.Fatal("current gen2 refresh token remained active after replay revocation")
	}
	if _, err := manager.LoadAccessToken(ctx, gen2.Access); err == nil {
		t.Fatal("current gen2 access token remained active after replay revocation")
	}
	if _, err := manager.LoadAccessToken(ctx, gen1.Access); err == nil {
		t.Fatal("previous gen1 grace access token remained active after replay revocation")
	}

	records := parseAuthLogRecords(t, logs.String())
	if !hasAuthLogReason(records, "refresh_replay_revoked") {
		t.Fatalf("missing refresh_replay_revoked record:\n%s", logs.String())
	}
	if hasAuthLogReason(records, "refresh_grace_accepted") {
		t.Fatalf("unexpected refresh_grace_accepted after window expiry:\n%s", logs.String())
	}
}

func TestOAuthRefreshOlderThanPreviousAlwaysRevokesEvenWithinGraceWindow(t *testing.T) {
	store := NewOAuthStore()
	manager, clientID := newOAuthFrameworkTestManager(t, store)
	ctx := oauthFrameworkTestContext(clientID, frameworkTestResource)

	gen1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	gen2 := refreshWithFramework(t, manager, clientID, ctx, gen1.Refresh)
	gen3 := refreshWithFramework(t, manager, clientID, ctx, gen2.Refresh)

	// 距离上次轮换几乎 0ms，但提交的是 gen1（<= N-2）：无论是否在宽限期内都必须立即吊销整条 Grant。
	if _, err := manager.RefreshAccessToken(ctx, refreshRequest(gen1.Refresh, clientID, frameworkTestResource)); err == nil {
		t.Fatal("N-2 refresh token accepted within grace window")
	}
	if _, err := manager.RefreshAccessToken(ctx, refreshRequest(gen3.Refresh, clientID, frameworkTestResource)); err == nil {
		t.Fatal("gen3 refresh remained active after N-2 replay revocation")
	}
	if _, err := manager.LoadAccessToken(ctx, gen3.Access); err == nil {
		t.Fatal("gen3 access remained active after N-2 replay revocation")
	}
	if _, err := manager.LoadAccessToken(ctx, gen2.Access); err == nil {
		t.Fatal("gen2 grace access remained active after N-2 replay revocation")
	}
}

func TestOAuthRefreshConcurrentRaceAndAccessGrace(t *testing.T) {
	t.Run("two concurrent refresh requests converge without revoking grant", func(t *testing.T) {
		store := NewOAuthStore()
		manager, clientID := newOAuthFrameworkTestManager(t, store)
		ctx := oauthFrameworkTestContext(clientID, frameworkTestResource)

		gen1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)

		type result struct {
			access  string
			refresh string
			err     error
		}
		results := make([]result, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range results {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				info, err := manager.RefreshAccessToken(ctx, refreshRequest(gen1.Refresh, clientID, frameworkTestResource))
				if err != nil {
					results[idx].err = err
					return
				}
				results[idx].access = info.GetAccess()
				results[idx].refresh = info.GetRefresh()
			}(i)
		}
		close(start)
		wg.Wait()

		var generations []uint64
		var latestRefresh string
		for i, res := range results {
			if res.err != nil {
				t.Fatalf("concurrent refresh[%d] failed: %v", i, res.err)
			}
			claims, ok := store.verifyRefreshToken(res.refresh)
			if !ok {
				t.Fatalf("concurrent refresh[%d] returned unverifiable refresh token", i)
			}
			generations = append(generations, claims.Generation)
			if claims.Generation == 3 {
				latestRefresh = res.refresh
			}
		}
		if len(generations) != 2 || (generations[0] == generations[1]) ||
			!((generations[0] == 2 && generations[1] == 3) || (generations[0] == 3 && generations[1] == 2)) {
			t.Fatalf("concurrent generations = %v, want {2, 3}", generations)
		}

		// 并发读取两个刚签发的 access_token（当代 + 上一代宽限），确认无竞态且均放行。
		var accessWG sync.WaitGroup
		for i := 0; i < 8; i++ {
			token := results[i%2].access
			accessWG.Add(1)
			go func(tok string) {
				defer accessWG.Done()
				if _, err := manager.LoadAccessToken(ctx, tok); err != nil {
					t.Errorf("LoadAccessToken failed during concurrent access: %v", err)
				}
			}(token)
		}
		accessWG.Wait()

		// 使用最新代 gen3 继续刷新仍畅通无阻。
		gen4 := refreshWithFramework(t, manager, clientID, ctx, latestRefresh)
		if _, err := manager.LoadAccessToken(ctx, gen4.Access); err != nil {
			t.Fatalf("gen4 access token rejected after concurrent convergence: %v", err)
		}
	})

	t.Run("excessive concurrent replays revoke grant safely", func(t *testing.T) {
		store := NewOAuthStore()
		manager, clientID := newOAuthFrameworkTestManager(t, store)
		ctx := oauthFrameworkTestContext(clientID, frameworkTestResource)

		gen1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
		claims1, ok := store.verifyRefreshToken(gen1.Refresh)
		if !ok {
			t.Fatal("verifyRefreshToken(gen1) failed")
		}

		const workers = 4
		errs := make([]error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, errs[idx] = manager.RefreshAccessToken(ctx, refreshRequest(gen1.Refresh, clientID, frameworkTestResource))
			}(i)
		}
		close(start)
		wg.Wait()

		succeeded := 0
		failed := 0
		for _, err := range errs {
			if err == nil {
				succeeded++
			} else {
				failed++
			}
		}
		if succeeded > 2 || failed < 2 {
			t.Fatalf("concurrent replay outcomes: succeeded=%d failed=%d, want succeeded<=2 and failed>=2", succeeded, failed)
		}

		store.mu.Lock()
		grant := store.grants[claims1.GrantID]
		store.mu.Unlock()
		if !grant.Revoked {
			t.Fatalf("grant was not revoked after %d concurrent replays: %#v", workers, grant)
		}
	})
}

func TestOAuthGraceAndRevocationPersistAcrossReloadAndLegacyJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oauth", "state-v1.json")
	store, err := NewPersistentOAuthStore(path, frameworkTestKey)
	if err != nil {
		t.Fatal(err)
	}
	manager, clientID := newOAuthFrameworkTestManager(t, store)
	ctx := oauthFrameworkTestContext(clientID, frameworkTestResource)

	gen1 := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	gen2 := refreshWithFramework(t, manager, clientID, ctx, gen1.Refresh)

	// 持久化文件绝不包含明文 token。
	stateBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{gen1.Access, gen1.Refresh, gen2.Access, gen2.Refresh} {
		if strings.Contains(string(stateBytes), secret) {
			t.Fatalf("persisted state leaked raw token %q", secret)
		}
	}

	// 重启重载后，宽限期内的上一代 access_token 与 N-1 refresh_token 仍能按预期工作。
	reloaded, err := NewPersistentOAuthStore(path, frameworkTestKey)
	if err != nil {
		t.Fatal(err)
	}
	reloadedManager := NewOAuthManager(reloaded, frameworkTestKey, 3600, 90*24*time.Hour)

	if _, err := reloadedManager.LoadAccessToken(ctx, gen1.Access); err != nil {
		t.Fatalf("reloaded store rejected previous access token within grace window: %v", err)
	}
	if _, err := reloadedManager.LoadAccessToken(ctx, gen2.Access); err != nil {
		t.Fatalf("reloaded store rejected current access token: %v", err)
	}
	gen3 := refreshWithFramework(t, reloadedManager, clientID, ctx, gen1.Refresh)

	// 触发重放吊销后再重启重载，吊销状态必须持久化保留且所有 token 均不可用。
	if _, err := reloadedManager.RefreshAccessToken(ctx, refreshRequest(gen1.Refresh, clientID, frameworkTestResource)); err == nil {
		t.Fatal("reloaded store accepted N-2 refresh replay")
	}
	reloadedAfterRevoke, err := NewPersistentOAuthStore(path, frameworkTestKey)
	if err != nil {
		t.Fatal(err)
	}
	revokedManager := NewOAuthManager(reloadedAfterRevoke, frameworkTestKey, 3600, 90*24*time.Hour)
	if _, err := revokedManager.LoadAccessToken(ctx, gen3.Access); err == nil {
		t.Fatal("current access token accepted after reload of revoked grant")
	}
	if _, err := revokedManager.LoadAccessToken(ctx, gen2.Access); err == nil {
		t.Fatal("previous grace access token accepted after reload of revoked grant")
	}
	if _, err := revokedManager.RefreshAccessToken(ctx, refreshRequest(gen3.Refresh, clientID, frameworkTestResource)); err == nil {
		t.Fatal("refresh token accepted after reload of revoked grant")
	}

	// 兼容旧版 v1 状态文件（无 last_rotated_at_ms / previous_access_* 字段）：回退使用 refresh_issued_at*1000。
	legacyPath := filepath.Join(t.TempDir(), "oauth", "legacy-v1.json")
	legacyStore, err := NewPersistentOAuthStore(legacyPath, frameworkTestKey)
	if err != nil {
		t.Fatal(err)
	}
	legacyManager, legacyClientID := newOAuthFrameworkTestManager(t, legacyStore)
	legacyCtx := oauthFrameworkTestContext(legacyClientID, frameworkTestResource)
	legacyGen1 := authorizeAndExchangeWithFramework(t, legacyManager, legacyClientID, legacyCtx)
	legacyGen2 := refreshWithFramework(t, legacyManager, legacyClientID, legacyCtx, legacyGen1.Refresh)

	rawLegacy, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	var rawState map[string]any
	if err := json.Unmarshal(rawLegacy, &rawState); err != nil {
		t.Fatal(err)
	}
	rawGrants := rawState["grants"].(map[string]any)
	for _, entry := range rawGrants {
		grantMap := entry.(map[string]any)
		delete(grantMap, "last_rotated_at_ms")
		delete(grantMap, "previous_access_token_hash")
		delete(grantMap, "previous_access_generation")
		delete(grantMap, "previous_access_grace_until")
		delete(grantMap, "refresh_grace_anchor_gen")
		delete(grantMap, "refresh_grace_used_count")
		grantMap["refresh_issued_at"] = time.Now().Add(-5 * time.Second).Unix()
	}
	encodedLegacy, err := json.Marshal(rawState)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, encodedLegacy, 0o600); err != nil {
		t.Fatal(err)
	}

	upgradedStore, err := NewPersistentOAuthStore(legacyPath, frameworkTestKey)
	if err != nil {
		t.Fatalf("reload legacy v1 JSON failed: %v", err)
	}
	upgradedManager := NewOAuthManager(upgradedStore, frameworkTestKey, 3600, 90*24*time.Hour)
	if _, err := upgradedManager.LoadAccessToken(legacyCtx, legacyGen2.Access); err != nil {
		t.Fatalf("upgraded legacy store rejected current access token: %v", err)
	}
	legacyGen3 := refreshWithFramework(t, upgradedManager, legacyClientID, legacyCtx, legacyGen1.Refresh)
	if _, err := upgradedManager.LoadAccessToken(legacyCtx, legacyGen3.Access); err != nil {
		t.Fatalf("upgraded legacy store rejected grace-refreshed access token: %v", err)
	}
}
