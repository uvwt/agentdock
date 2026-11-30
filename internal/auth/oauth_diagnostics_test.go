package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-oauth2/oauth2/v4/models"
)

func TestOAuthRefreshDiagnosticsLogSanitizedReasons(t *testing.T) {
	var logs bytes.Buffer
	previousLogger := slog.Default()
	defer slog.SetDefault(previousLogger)
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))

	store := NewOAuthStore()
	manager, clientID := newOAuthFrameworkTestManager(t, store)
	ctx := oauthFrameworkTestContext(clientID, frameworkTestResource)

	first := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	second := refreshWithFramework(t, manager, clientID, ctx, first.Refresh)

	// 1. 签名校验失败
	badRefresh := "tampered-refresh-token-secret-value"
	if info, err := store.GetByRefresh(ctx, badRefresh); err != nil || info != nil {
		t.Fatalf("GetByRefresh(bad) = (%v, %v), want (nil, nil)", info, err)
	}

	// 2. resource / client 不匹配（不吊销）
	wrongResourceCtx := oauthFrameworkTestContext(clientID, "https://other.example/mcp")
	if info, err := store.GetByRefresh(wrongResourceCtx, second.Refresh); err != nil || info != nil {
		t.Fatalf("GetByRefresh(wrong resource) = (%v, %v), want (nil, nil)", info, err)
	}
	wrongClientID := "adcr_other_client_secret_identifier"
	wrongClientCtx := oauthFrameworkTestContext(wrongClientID, frameworkTestResource)
	if info, err := store.GetByRefresh(wrongClientCtx, second.Refresh); err != nil || info != nil {
		t.Fatalf("GetByRefresh(wrong client) = (%v, %v), want (nil, nil)", info, err)
	}

	// 3. 未来代际不匹配（不吊销）
	claims, ok := store.verifyRefreshToken(second.Refresh)
	if !ok {
		t.Fatal("verifyRefreshToken(second) failed")
	}
	futureRefresh, err := store.signRefreshToken(refreshTokenClaims{
		GrantID:    claims.GrantID,
		Generation: claims.Generation + 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := store.GetByRefresh(ctx, futureRefresh); err != nil || info != nil {
		t.Fatalf("GetByRefresh(future generation) = (%v, %v), want (nil, nil)", info, err)
	}

	// 4. 宽限期内首次重试 N-1 代 refresh_token -> 安全收敛放行（refresh_grace_accepted），推进到第 3 代
	graceThird := refreshWithFramework(t, manager, clientID, ctx, first.Refresh)

	// 5. 再次提交已落到 N-2 的第 1 代 refresh_token -> 立即吊销整条授权链（refresh_replay_revoked）
	if info, err := store.GetByRefresh(ctx, first.Refresh); err != nil || info != nil {
		t.Fatalf("GetByRefresh(replay) = (%v, %v), want (nil, nil)", info, err)
	}

	// 6. 吊销后再次使用当前代际 -> grant_revoked
	if info, err := store.GetByRefresh(ctx, graceThird.Refresh); err != nil || info != nil {
		t.Fatalf("GetByRefresh(revoked) = (%v, %v), want (nil, nil)", info, err)
	}

	// 6. grant 不存在 -> grant_missing
	missingGrantID, err := RandomToken(24)
	if err != nil {
		t.Fatal(err)
	}
	missingRefresh, err := store.signRefreshToken(refreshTokenClaims{
		GrantID:    missingGrantID,
		Generation: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := store.GetByRefresh(ctx, missingRefresh); err != nil || info != nil {
		t.Fatalf("GetByRefresh(missing) = (%v, %v), want (nil, nil)", info, err)
	}

	// 7. grant 已过期 -> grant_expired
	expiredTokens := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	expiredClaims, ok := store.verifyRefreshToken(expiredTokens.Refresh)
	if !ok {
		t.Fatal("verifyRefreshToken(expiredTokens) failed")
	}
	store.mu.Lock()
	expiredGrant := store.grants[expiredClaims.GrantID]
	expiredGrant.ExpiresAt = time.Now().Add(-time.Minute).Unix()
	expiredGrant.AccessExpiresAt = time.Now().Add(-time.Minute).Unix()
	store.grants[expiredClaims.GrantID] = expiredGrant
	store.mu.Unlock()
	if info, err := store.GetByRefresh(ctx, expiredTokens.Refresh); err != nil || info != nil {
		t.Fatalf("GetByRefresh(expired) = (%v, %v), want (nil, nil)", info, err)
	}

	// 8. storeGrantTokens 校验失败分支（generation_mismatch）
	thirdTokens := authorizeAndExchangeWithFramework(t, manager, clientID, ctx)
	thirdClaims, ok := store.verifyRefreshToken(thirdTokens.Refresh)
	if !ok {
		t.Fatal("verifyRefreshToken(thirdTokens) failed")
	}
	skippedRefresh, err := store.signRefreshToken(refreshTokenClaims{
		GrantID:    thirdClaims.GrantID,
		Generation: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	badStoreInfo := models.NewToken()
	badStoreInfo.SetClientID(clientID)
	badStoreInfo.SetUserID(thirdClaims.GrantID)
	badStoreInfo.SetAccess("synthetic-access-secret-value")
	badStoreInfo.SetAccessCreateAt(time.Now())
	badStoreInfo.SetRefresh(skippedRefresh)
	badStoreInfo.SetRefreshCreateAt(time.Now())
	badStoreInfo.SetRefreshExpiresIn(time.Hour)
	badStoreInfo.SetExtension(url.Values{oauthResourceExtension: []string{frameworkTestResource}})
	if err := store.Create(context.Background(), badStoreInfo); err == nil {
		t.Fatal("store.Create(skipped generation) succeeded, want error")
	}

	rawLogs := logs.String()
	sensitiveValues := []string{
		first.Code,
		first.Access,
		first.Refresh,
		second.Access,
		second.Refresh,
		graceThird.Access,
		graceThird.Refresh,
		badRefresh,
		futureRefresh,
		missingRefresh,
		expiredTokens.Access,
		expiredTokens.Refresh,
		thirdTokens.Access,
		thirdTokens.Refresh,
		skippedRefresh,
		"synthetic-access-secret-value",
		clientID,
		wrongClientID,
		claims.GrantID,
		missingGrantID,
		frameworkTestKey,
	}
	for _, secret := range sensitiveValues {
		if secret != "" && strings.Contains(rawLogs, secret) {
			t.Fatalf("diagnostic log leaked sensitive value %q:\n%s", secret, rawLogs)
		}
	}

	records := parseAuthLogRecords(t, rawLogs)
	wantReasons := []string{
		"token_verify_failed",
		"resource_mismatch",
		"client_mismatch",
		"generation_mismatch",
		"refresh_grace_accepted",
		"refresh_replay_revoked",
		"grant_revoked",
		"grant_missing",
		"grant_expired",
	}
	for _, reason := range wantReasons {
		if !hasAuthLogReason(records, reason) {
			t.Fatalf("missing expected diagnostic reason %q in logs:\n%s", reason, rawLogs)
		}
	}

	graceRecord := findAuthLogRecord(records, "OAuth refresh token accepted in grace window", "refresh_grace_accepted")
	if graceRecord == nil {
		t.Fatalf("missing refresh_grace_accepted record:\n%s", rawLogs)
	}
	if graceRecord["token_generation"] != float64(1) || graceRecord["current_generation"] != float64(2) {
		t.Fatalf("unexpected grace generation fields: %#v", graceRecord)
	}
	if _, ok := graceRecord["elapsed_since_rotation_ms"].(float64); !ok {
		t.Fatalf("missing numeric elapsed_since_rotation_ms: %#v", graceRecord)
	}

	replayRecord := findAuthLogRecord(records, "OAuth refresh token rejected", "refresh_replay_revoked")
	if replayRecord == nil {
		t.Fatalf("missing refresh_replay_revoked record:\n%s", rawLogs)
	}
	if replayRecord["token_generation"] != float64(1) || replayRecord["current_generation"] != float64(3) {
		t.Fatalf("unexpected replay generation fields: %#v", replayRecord)
	}
	if _, ok := replayRecord["seconds_since_refresh"].(float64); !ok {
		t.Fatalf("missing numeric seconds_since_refresh: %#v", replayRecord)
	}
	if _, ok := replayRecord["grant_age_seconds"].(float64); !ok {
		t.Fatalf("missing numeric grant_age_seconds: %#v", replayRecord)
	}
}

func parseAuthLogRecords(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func hasAuthLogReason(records []map[string]any, reason string) bool {
	for _, record := range records {
		if record["reason"] == reason {
			return true
		}
	}
	return false
}

func findAuthLogRecord(records []map[string]any, msg, reason string) map[string]any {
	for _, record := range records {
		if record["msg"] == msg && record["reason"] == reason {
			return record
		}
	}
	return nil
}
