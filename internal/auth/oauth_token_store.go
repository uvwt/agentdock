package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	gooauth2 "github.com/go-oauth2/oauth2/v4"
	oautherrors "github.com/go-oauth2/oauth2/v4/errors"
	"github.com/go-oauth2/oauth2/v4/models"
)

func (s *OAuthStore) configureOAuthFramework(signingKey string, accessTTLSeconds int64, refreshTTL time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if value := strings.TrimSpace(signingKey); value != "" {
		s.signingKey = value
	}
	if accessTTLSeconds >= 0 {
		s.accessTTLSeconds = accessTTLSeconds
	}
	if refreshTTL > 0 {
		s.refreshTTL = refreshTTL
	}
}

func (s *OAuthStore) nextRefreshGeneration(grantID string, sourceGeneration uint64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	grant, ok := s.grants[grantID]
	if ok && grant.CurrentGeneration > 0 && sourceGeneration == grant.CurrentGeneration-1 {
		return grant.CurrentGeneration + 1
	}
	return sourceGeneration + 1
}

// Create 实现 go-oauth2 TokenStore。授权码保留在短期内存中；Access Token
// 只持久化 SHA-256，Refresh Token 只持久化代际，状态文件不保存原始令牌。
func (s *OAuthStore) Create(_ context.Context, info gooauth2.TokenInfo) error {
	if info == nil {
		return errors.New("OAuth token info is nil")
	}
	if code := strings.TrimSpace(info.GetCode()); code != "" && strings.TrimSpace(info.GetAccess()) == "" {
		return s.storeAuthorizationCode(code, info)
	}
	return s.storeGrantTokens(info)
}

func (s *OAuthStore) storeAuthorizationCode(raw string, info gooauth2.TokenInfo) error {
	resource := resourceFromTokenInfo(info)
	code := OAuthCode{
		ClientID:    strings.TrimSpace(info.GetClientID()),
		RedirectURI: strings.TrimSpace(info.GetRedirectURI()),
		Challenge:   strings.TrimSpace(info.GetCodeChallenge()),
		Resource:    resource,
		Scope:       strings.TrimSpace(info.GetScope()),
		GrantID:     strings.TrimSpace(info.GetUserID()),
		ExpiresAt:   info.GetCodeCreateAt().Add(info.GetCodeExpiresIn()),
	}
	if code.ClientID == "" || code.RedirectURI == "" || code.Challenge == "" ||
		code.Resource == "" || code.GrantID == "" || !code.ExpiresAt.After(time.Now()) {
		return errors.New("OAuth authorization code metadata is incomplete")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredCodesLocked(time.Now())
	if _, exists := s.codes[raw]; exists {
		return errors.New("OAuth authorization code already exists")
	}
	if len(s.codes) >= maxOAuthCodes {
		return fmt.Errorf("OAuth authorization code limit %d reached", maxOAuthCodes)
	}
	s.codes[raw] = code
	return nil
}

func (s *OAuthStore) storeGrantTokens(info gooauth2.TokenInfo) error {
	clientID := strings.TrimSpace(info.GetClientID())
	grantID := strings.TrimSpace(info.GetUserID())
	resource := resourceFromTokenInfo(info)
	access := strings.TrimSpace(info.GetAccess())
	refresh := strings.TrimSpace(info.GetRefresh())
	if clientID == "" || grantID == "" || resource == "" || access == "" {
		slog.Warn("OAuth grant token store rejected", "reason", "metadata_incomplete", "has_refresh", refresh != "")
		return errors.New("OAuth access token metadata is incomplete")
	}

	var generation uint64
	if refresh != "" {
		claims, ok := s.verifyRefreshToken(refresh)
		if !ok {
			slog.Warn("OAuth grant token store rejected", "reason", "token_verify_failed")
			return oautherrors.ErrInvalidRefreshToken
		}
		if claims.GrantID != grantID {
			slog.Warn("OAuth grant token store rejected", "reason", "grant_mismatch", "token_generation", claims.Generation)
			return oautherrors.ErrInvalidRefreshToken
		}
		generation = claims.Generation
	}

	accessIssuedAt := info.GetAccessCreateAt()
	s.mu.Lock()
	defer s.mu.Unlock()
	nowTime := time.Now()
	now := nowTime.Unix()
	nowMs := nowTime.UnixMilli()
	accessNeverExpires := s.accessTTLSeconds == 0
	var accessExpiresAt int64
	if !accessNeverExpires {
		var ok bool
		accessExpiresAt, ok = unixAfterSeconds(accessIssuedAt, s.accessTTLSeconds)
		if !ok {
			slog.Warn("OAuth grant token store rejected", "reason", "lifetime_overflow", "token_generation", generation)
			return errors.New("OAuth access token lifetime overflows Unix time")
		}
	}
	grantExpiresAt := accessExpiresAt
	refreshIssuedAt := time.Time{}
	if refresh != "" {
		refreshIssuedAt = info.GetRefreshCreateAt()
		grantExpiresAt = refreshIssuedAt.Add(info.GetRefreshExpiresIn()).Unix()
	}
	if (!accessNeverExpires && accessExpiresAt <= now) || (grantExpiresAt != 0 && grantExpiresAt <= now) {
		slog.Warn("OAuth grant token store rejected", "reason", "lifetime_expired", "token_generation", generation)
		return errors.New("OAuth token lifetime is already expired")
	}
	s.pruneExpiredGrantsLocked(now)
	previous, exists := s.grants[grantID]
	usedRefreshGrace := false
	if exists {
		// 失败分支只记录固定枚举原因和脱敏代际/耗时指标，绝不输出令牌或客户端标识。
		if previous.Revoked {
			logOAuthGrantWarn("OAuth grant token store rejected", "grant_revoked", previous, generation, now)
			return oautherrors.ErrInvalidGrant
		}
		if previous.ClientID != clientID {
			logOAuthGrantWarn("OAuth grant token store rejected", "client_mismatch", previous, generation, now)
			return oautherrors.ErrInvalidGrant
		}
		if !EquivalentResourceURI(previous.Resource, resource) {
			logOAuthGrantWarn("OAuth grant token store rejected", "resource_mismatch", previous, generation, now)
			return oautherrors.ErrInvalidGrant
		}
		if previous.Scope != "" && previous.Scope != strings.TrimSpace(info.GetScope()) {
			logOAuthGrantWarn("OAuth grant token store rejected", "scope_mismatch", previous, generation, now)
			return oautherrors.ErrInvalidScope
		}
		if refresh != "" {
			sourceGen, graceAlreadyLogged := refreshSourceMetaFromTokenInfo(info)
			switch {
			case sourceGen == 0 || sourceGen == previous.CurrentGeneration:
				if generation != previous.CurrentGeneration+1 {
					logOAuthGrantWarn("OAuth grant token store rejected", "generation_mismatch", previous, generation, now)
					return oautherrors.ErrInvalidRefreshToken
				}
			case sourceGen < previous.CurrentGeneration:
				// 再次在写锁内核验宽限窗口与次数上限，兜住两个请求同时通过 GetByRefresh 的并发竞态。
				elapsedMs, graceOK := canAcceptRefreshGrace(previous, sourceGen, nowMs)
				if !graceOK {
					revoked, err := s.revokeGrantReplayLocked(grantID, previous)
					if err != nil {
						return err
					}
					logOAuthGrantWarn("OAuth refresh token rejected", "refresh_replay_revoked", revoked, sourceGen, now)
					return oautherrors.ErrInvalidRefreshToken
				}
				targetGen := previous.CurrentGeneration + 1
				if generation != targetGen {
					reSigned, err := signRefreshTokenWithKey(refreshTokenClaims{
						GrantID:    grantID,
						Generation: targetGen,
					}, s.signingKey)
					if err != nil {
						return err
					}
					info.SetRefresh(reSigned)
					refresh = reSigned
					generation = targetGen
				}
				usedRefreshGrace = true
				if !graceAlreadyLogged {
					logOAuthRefreshGraceAccepted(previous, sourceGen, elapsedMs, previous.RefreshGraceUsedCount+1, now)
				}
			default:
				logOAuthGrantWarn("OAuth grant token store rejected", "generation_mismatch", previous, generation, now)
				return oautherrors.ErrInvalidRefreshToken
			}
		}
	} else {
		if len(s.grants) >= maxOAuthGrants {
			slog.Warn("OAuth grant token store rejected", "reason", "grant_limit_reached", "token_generation", generation)
			return fmt.Errorf("OAuth grant limit %d reached", maxOAuthGrants)
		}
		if refresh != "" && generation != 1 {
			slog.Warn("OAuth grant token store rejected",
				"reason", "generation_mismatch",
				"token_generation", generation,
				"current_generation", uint64(0),
			)
			return oautherrors.ErrInvalidRefreshToken
		}
	}

	createdAt := accessIssuedAt.Unix()
	if createdAt <= 0 {
		createdAt = now
	}
	if exists {
		createdAt = grantOriginUnix(previous)
		if createdAt <= 0 {
			createdAt = accessIssuedAt.Unix()
		}
		if createdAt <= 0 {
			createdAt = now
		}
	}

	grant := OAuthGrant{
		ClientID:           clientID,
		Resource:           resource,
		Scope:              strings.TrimSpace(info.GetScope()),
		AccessTokenHash:    hashOAuthToken(access),
		AccessIssuedAt:     accessIssuedAt.Unix(),
		AccessExpiresAt:    accessExpiresAt,
		AccessNeverExpires: accessNeverExpires,
		CreatedAt:          createdAt,
		CurrentGeneration:  generation,
		ExpiresAt:          grantExpiresAt,
	}
	if !refreshIssuedAt.IsZero() {
		grant.RefreshIssuedAt = refreshIssuedAt.Unix()
		grant.LastRotatedAtMs = nowMs
	}
	if exists && previous.AccessTokenHash != "" && previous.AccessTokenHash != grant.AccessTokenHash {
		if graceUntil := previousAccessGraceUntil(previous, now); graceUntil > now {
			grant.PreviousAccessTokenHash = previous.AccessTokenHash
			grant.PreviousAccessGeneration = previous.CurrentGeneration
			grant.PreviousAccessGraceUntil = graceUntil
		}
	}
	if usedRefreshGrace {
		// 记录本轮宽限收敛已消耗的配额；下一次使用最新代正常刷新成功后自动清零。
		grant.RefreshGraceAnchorGen = previous.CurrentGeneration
		grant.RefreshGraceUsedCount = previous.RefreshGraceUsedCount + 1
	}

	s.removeGrantAccessIndexLocked(previous)
	s.grants[grantID] = grant
	s.indexGrantAccessLocked(grantID, grant)
	if err := s.persistStateLocked(); err != nil {
		s.removeGrantAccessIndexLocked(grant)
		if exists {
			s.grants[grantID] = previous
			s.indexGrantAccessLocked(grantID, previous)
		} else {
			delete(s.grants, grantID)
		}
		return err
	}
	secondsSincePrevRefresh := int64(-1)
	if exists {
		secondsSincePrevRefresh = grantSecondsSinceRefresh(previous, now)
	}
	slog.Info("OAuth grant tokens stored",
		"is_refresh", exists,
		"has_refresh", refresh != "",
		"used_refresh_grace", usedRefreshGrace,
		"current_generation", grant.CurrentGeneration,
		"access_ttl_seconds", s.accessTTLSeconds,
		"seconds_since_refresh", secondsSincePrevRefresh,
		"grant_age_seconds", grantAgeSeconds(grant, now),
	)
	return nil
}

func (s *OAuthStore) RemoveByCode(_ context.Context, raw string) error {
	raw = strings.TrimSpace(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	code, ok := s.codes[raw]
	if !ok {
		return nil
	}
	code.Redeemed = true
	s.codes[raw] = code
	return nil
}

func (s *OAuthStore) RemoveByAccess(_ context.Context, raw string) error {
	return s.revokeByAccess(raw)
}

func (s *OAuthStore) RemoveByRefresh(_ context.Context, raw string) error {
	claims, ok := s.verifyRefreshToken(raw)
	if !ok {
		return nil
	}
	s.mu.Lock()
	refreshTTL := s.refreshTTL
	s.mu.Unlock()
	return s.RevokeGrant(claims.GrantID, refreshTTL)
}

func (s *OAuthStore) GetByCode(ctx context.Context, raw string) (gooauth2.TokenInfo, error) {
	raw = strings.TrimSpace(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredCodesLocked(time.Now())
	code, ok := s.codes[raw]
	if !ok {
		return nil, nil
	}
	if code.Redeemed {
		if err := s.revokeCodeFamilyLocked(code); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if resource := oauthResourceFromContext(ctx); resource != "" && !EquivalentResourceURI(code.Resource, resource) {
		return nil, nil
	}
	if clientID := oauthClientFromContext(ctx); clientID != "" && code.ClientID != clientID {
		return nil, nil
	}
	return tokenInfoForCode(raw, code), nil
}

func (s *OAuthStore) GetByAccess(ctx context.Context, raw string) (gooauth2.TokenInfo, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	hash := hashOAuthToken(raw)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	s.pruneExpiredGrantsLocked(now)
	grantID := s.accessIndex[hash]
	if grantID == "" {
		request := oauthRequestFromContext(ctx)
		if request.issuer == "" || request.resource == "" {
			slog.Warn("OAuth access token rejected", "reason", "access_not_found")
			return nil, nil
		}
		legacyGrantID, ok := validateLegacyAccessToken(raw, request.issuer, request.resource, s.signingKey)
		if !ok {
			slog.Warn("OAuth access token rejected", "reason", "access_not_found")
			return nil, nil
		}
		grantID = legacyGrantID
	}
	grant, ok := s.grants[grantID]
	if !ok {
		slog.Warn("OAuth access token rejected", "reason", "grant_missing")
		return nil, nil
	}
	if grant.Revoked {
		logOAuthGrantWarn("OAuth access token rejected", "grant_revoked", grant, 0, now)
		return nil, nil
	}
	if expected := oauthResourceFromContext(ctx); expected != "" && !EquivalentResourceURI(grant.Resource, expected) {
		logOAuthGrantWarn("OAuth access token rejected", "resource_mismatch", grant, 0, now)
		return nil, nil
	}
	if clientID := oauthClientFromContext(ctx); clientID != "" && grant.ClientID != clientID {
		logOAuthGrantWarn("OAuth access token rejected", "client_mismatch", grant, 0, now)
		return nil, nil
	}
	// 区分当前代 access_token 与上一代宽限期 access_token，避免刷新瞬间在途 /mcp 请求吃 401。
	if grant.AccessTokenHash != "" && grant.AccessTokenHash != hash {
		if grant.PreviousAccessTokenHash == "" || grant.PreviousAccessTokenHash != hash {
			logOAuthGrantWarn("OAuth access token rejected", "access_hash_mismatch", grant, 0, now)
			return nil, nil
		}
		if grant.PreviousAccessGraceUntil <= now {
			delete(s.accessIndex, hash)
			logOAuthGrantWarn("OAuth access token rejected", "previous_access_grace_expired", grant, grant.PreviousAccessGeneration, now)
			return nil, nil
		}
		slog.Info("OAuth access token accepted in grace window",
			"reason", "previous_access_grace_accepted",
			"token_generation", grant.PreviousAccessGeneration,
			"current_generation", grant.CurrentGeneration,
			"grace_remaining_seconds", grant.PreviousAccessGraceUntil-now,
			"seconds_since_refresh", grantSecondsSinceRefresh(grant, now),
			"grant_age_seconds", grantAgeSeconds(grant, now),
		)
		return tokenInfoForGraceAccess(grantID, grant, raw, now), nil
	}
	if !grant.AccessNeverExpires && (grant.AccessExpiresAt == 0 || grant.AccessExpiresAt <= now) {
		logOAuthGrantWarn("OAuth access token rejected", "access_expired", grant, 0, now)
		return nil, nil
	}
	return tokenInfoForGrant(grantID, grant, raw, "", s.accessTTLSeconds, s.refreshTTL), nil
}

func (s *OAuthStore) GetByRefresh(ctx context.Context, raw string) (gooauth2.TokenInfo, error) {
	claims, ok := s.verifyRefreshToken(raw)
	if !ok {
		slog.Warn("OAuth refresh token rejected", "reason", "token_verify_failed")
		return nil, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	nowTime := time.Now()
	now := nowTime.Unix()
	nowMs := nowTime.UnixMilli()
	beforePrune, existedBeforePrune := s.grants[claims.GrantID]
	s.pruneExpiredGrantsLocked(now)
	grant, ok := s.grants[claims.GrantID]
	if !ok {
		// 清理前先记录快照，便于区分“授权不存在”与“刚因过期/吊销被清理”。
		if existedBeforePrune && beforePrune.Revoked {
			logOAuthGrantWarn("OAuth refresh token rejected", "grant_revoked", beforePrune, claims.Generation, now)
		} else if existedBeforePrune && beforePrune.ExpiresAt <= now {
			logOAuthGrantWarn("OAuth refresh token rejected", "grant_expired", beforePrune, claims.Generation, now)
		} else {
			slog.Warn("OAuth refresh token rejected", "reason", "grant_missing", "token_generation", claims.Generation)
		}
		return nil, nil
	}
	if grant.Revoked {
		logOAuthGrantWarn("OAuth refresh token rejected", "grant_revoked", grant, claims.Generation, now)
		return nil, nil
	}
	if grant.ExpiresAt <= now {
		logOAuthGrantWarn("OAuth refresh token rejected", "grant_expired", grant, claims.Generation, now)
		return nil, nil
	}
	if expected := oauthResourceFromContext(ctx); expected != "" && !EquivalentResourceURI(grant.Resource, expected) {
		logOAuthGrantWarn("OAuth refresh token rejected", "resource_mismatch", grant, claims.Generation, now)
		return nil, nil
	}
	if clientID := oauthClientFromContext(ctx); clientID != "" && grant.ClientID != clientID {
		logOAuthGrantWarn("OAuth refresh token rejected", "client_mismatch", grant, claims.Generation, now)
		return nil, nil
	}
	if claims.Generation != grant.CurrentGeneration {
		if claims.Generation < grant.CurrentGeneration {
			if elapsedMs, graceOK := canAcceptRefreshGrace(grant, claims.Generation, nowMs); graceOK {
				logOAuthRefreshGraceAccepted(grant, claims.Generation, elapsedMs, grant.RefreshGraceUsedCount+1, now)
				return tokenInfoForRefreshGrant(claims.GrantID, grant, raw, claims.Generation, true, s.accessTTLSeconds, s.refreshTTL), nil
			}
			revoked, err := s.revokeGrantReplayLocked(claims.GrantID, grant)
			if err != nil {
				return nil, err
			}
			logOAuthGrantWarn("OAuth refresh token rejected", "refresh_replay_revoked", revoked, claims.Generation, now)
			return nil, nil
		}
		logOAuthGrantWarn("OAuth refresh token rejected", "generation_mismatch", grant, claims.Generation, now)
		return nil, nil
	}
	return tokenInfoForRefreshGrant(claims.GrantID, grant, raw, claims.Generation, false, s.accessTTLSeconds, s.refreshTTL), nil
}

func (s *OAuthStore) revokeGrantReplayLocked(grantID string, previous OAuthGrant) (OAuthGrant, error) {
	revoked := previous
	revoked.Revoked = true
	clearGrantAccessGrace(&revoked)
	s.removeGrantAccessIndexLocked(previous)
	s.grants[grantID] = revoked
	if err := s.persistStateLocked(); err != nil {
		s.grants[grantID] = previous
		s.indexGrantAccessLocked(grantID, previous)
		return previous, err
	}
	return revoked, nil
}

func previousAccessGraceUntil(previous OAuthGrant, now int64) int64 {
	graceUntil := now + int64(oauthPreviousAccessGraceWindow/time.Second)
	if previous.AccessNeverExpires {
		return graceUntil
	}
	if previous.AccessExpiresAt <= now {
		return 0
	}
	if previous.AccessExpiresAt < graceUntil {
		return previous.AccessExpiresAt
	}
	return graceUntil
}

func grantLastRotatedAtMs(grant OAuthGrant) int64 {
	if grant.LastRotatedAtMs > 0 {
		return grant.LastRotatedAtMs
	}
	if grant.RefreshIssuedAt > 0 {
		return grant.RefreshIssuedAt * 1000
	}
	return 0
}

// canAcceptRefreshGrace 判断提交的旧代 refresh_token 是否满足短宽限收敛条件：
// 1. 必须是紧邻上一代（CurrentGeneration - 1），<= N-2 一律按重放处理；
// 2. 当前宽限周期内尚未达到放行次数上限，杜绝链式无限宽限；
// 3. 距离最近一次轮换的耗时处于 [0, 30s] 窗口内。
func canAcceptRefreshGrace(grant OAuthGrant, tokenGeneration uint64, nowMs int64) (int64, bool) {
	if grant.CurrentGeneration <= 1 || tokenGeneration != grant.CurrentGeneration-1 {
		return -1, false
	}
	if grant.RefreshGraceUsedCount >= oauthRefreshGraceMaxUses {
		return -1, false
	}
	rotatedAtMs := grantLastRotatedAtMs(grant)
	if rotatedAtMs <= 0 {
		return -1, false
	}
	elapsedMs := nowMs - rotatedAtMs
	if elapsedMs < 0 || elapsedMs > oauthRefreshGraceWindow.Milliseconds() {
		return elapsedMs, false
	}
	return elapsedMs, true
}

func logOAuthRefreshGraceAccepted(grant OAuthGrant, tokenGeneration uint64, elapsedMs int64, graceUsedCount uint32, now int64) {
	slog.Info("OAuth refresh token accepted in grace window",
		"reason", "refresh_grace_accepted",
		"token_generation", tokenGeneration,
		"current_generation", grant.CurrentGeneration,
		"elapsed_since_rotation_ms", elapsedMs,
		"grace_window_ms", oauthRefreshGraceWindow.Milliseconds(),
		"grace_used_count", graceUsedCount,
		"grant_age_seconds", grantAgeSeconds(grant, now),
	)
}

func logOAuthGrantWarn(message, reason string, grant OAuthGrant, tokenGeneration uint64, now int64) {
	slog.Warn(message,
		"reason", reason,
		"token_generation", tokenGeneration,
		"current_generation", grant.CurrentGeneration,
		"seconds_since_refresh", grantSecondsSinceRefresh(grant, now),
		"grant_age_seconds", grantAgeSeconds(grant, now),
	)
}

func grantSecondsSinceRefresh(grant OAuthGrant, now int64) int64 {
	if grant.RefreshIssuedAt <= 0 {
		return -1
	}
	return now - grant.RefreshIssuedAt
}

func grantOriginUnix(grant OAuthGrant) int64 {
	if grant.CreatedAt > 0 {
		return grant.CreatedAt
	}
	if grant.RefreshIssuedAt > 0 {
		return grant.RefreshIssuedAt
	}
	return grant.AccessIssuedAt
}

func grantAgeSeconds(grant OAuthGrant, now int64) int64 {
	origin := grantOriginUnix(grant)
	if origin <= 0 {
		return -1
	}
	return now - origin
}

func (s *OAuthStore) revokeByAccess(raw string) error {
	hash := hashOAuthToken(strings.TrimSpace(raw))
	s.mu.Lock()
	grantID := s.accessIndex[hash]
	refreshTTL := s.refreshTTL
	s.mu.Unlock()
	if grantID == "" {
		return nil
	}
	return s.RevokeGrant(grantID, refreshTTL)
}

func (s *OAuthStore) revokeCodeFamilyLocked(code OAuthCode) error {
	now := time.Now()
	previous, existed := s.grants[code.GrantID]
	grant := previous
	grant.ClientID = code.ClientID
	grant.Resource = code.Resource
	grant.Revoked = true
	clearGrantAccessGrace(&grant)
	if grant.ExpiresAt < now.Add(s.refreshTTL).Unix() {
		grant.ExpiresAt = now.Add(s.refreshTTL).Unix()
	}
	s.removeGrantAccessIndexLocked(previous)
	s.grants[code.GrantID] = grant
	if err := s.persistStateLocked(); err != nil {
		if existed {
			s.grants[code.GrantID] = previous
			s.indexGrantAccessLocked(code.GrantID, previous)
		} else {
			delete(s.grants, code.GrantID)
		}
		return err
	}
	return nil
}

func tokenInfoForCode(raw string, code OAuthCode) gooauth2.TokenInfo {
	info := models.NewToken()
	info.SetClientID(code.ClientID)
	info.SetUserID(code.GrantID)
	info.SetRedirectURI(code.RedirectURI)
	info.SetCode(raw)
	info.SetCodeCreateAt(code.ExpiresAt.Add(-5 * time.Minute))
	info.SetCodeExpiresIn(5 * time.Minute)
	info.SetCodeChallenge(code.Challenge)
	info.SetCodeChallengeMethod(gooauth2.CodeChallengeS256)
	info.SetScope(code.Scope)
	info.SetExtension(url.Values{oauthResourceExtension: []string{code.Resource}})
	return info
}

func tokenInfoForGrant(grantID string, grant OAuthGrant, access, refresh string, accessTTLSeconds int64, refreshTTL time.Duration) gooauth2.TokenInfo {
	info := models.NewToken()
	info.SetClientID(grant.ClientID)
	info.SetUserID(grantID)
	info.SetAccess(access)
	info.SetRefresh(refresh)
	info.SetScope(grant.Scope)
	info.SetExtension(url.Values{oauthResourceExtension: []string{grant.Resource}})

	accessIssuedAt := time.Unix(grant.AccessIssuedAt, 0)
	if grant.AccessIssuedAt == 0 {
		accessIssuedAt = time.Now()
	}
	info.SetAccessCreateAt(accessIssuedAt)
	if grant.AccessNeverExpires {
		info.SetAccessExpiresIn(0)
	} else if grant.AccessExpiresAt > grant.AccessIssuedAt {
		info.SetAccessExpiresIn(oauthFrameworkTTL(grant.AccessExpiresAt - grant.AccessIssuedAt))
	} else {
		info.SetAccessExpiresIn(oauthFrameworkTTL(accessTTLSeconds))
	}

	if refresh != "" {
		refreshIssuedAt := time.Unix(grant.RefreshIssuedAt, 0)
		if grant.RefreshIssuedAt == 0 {
			refreshIssuedAt = time.Unix(grant.ExpiresAt, 0).Add(-refreshTTL)
		}
		info.SetRefreshCreateAt(refreshIssuedAt)
		info.SetRefreshExpiresIn(time.Unix(grant.ExpiresAt, 0).Sub(refreshIssuedAt))
	}
	return info
}

func tokenInfoForRefreshGrant(
	grantID string,
	grant OAuthGrant,
	refresh string,
	sourceGeneration uint64,
	graceLogged bool,
	accessTTLSeconds int64,
	refreshTTL time.Duration,
) gooauth2.TokenInfo {
	info := tokenInfoForGrant(grantID, grant, "", refresh, accessTTLSeconds, refreshTTL)
	if extendable, ok := info.(gooauth2.ExtendableTokenInfo); ok {
		ext := extendable.GetExtension()
		if ext == nil {
			ext = url.Values{}
		}
		ext.Set(oauthRefreshSourceGenExtension, strconv.FormatUint(sourceGeneration, 10))
		if graceLogged {
			ext.Set(oauthRefreshGraceLoggedExtension, "1")
		}
		extendable.SetExtension(ext)
	}
	return info
}

func tokenInfoForGraceAccess(grantID string, grant OAuthGrant, access string, now int64) gooauth2.TokenInfo {
	info := models.NewToken()
	info.SetClientID(grant.ClientID)
	info.SetUserID(grantID)
	info.SetAccess(access)
	info.SetScope(grant.Scope)
	info.SetExtension(url.Values{oauthResourceExtension: []string{grant.Resource}})
	info.SetAccessCreateAt(time.Unix(now, 0))
	info.SetAccessExpiresIn(oauthFrameworkTTL(grant.PreviousAccessGraceUntil - now))
	return info
}

func refreshSourceMetaFromTokenInfo(info gooauth2.TokenInfo) (uint64, bool) {
	extension, ok := info.(gooauth2.ExtendableTokenInfo)
	if !ok {
		return 0, false
	}
	ext := extension.GetExtension()
	rawGen := strings.TrimSpace(ext.Get(oauthRefreshSourceGenExtension))
	if rawGen == "" {
		return 0, false
	}
	parsed, err := strconv.ParseUint(rawGen, 10, 64)
	if err != nil {
		return 0, false
	}
	return parsed, ext.Get(oauthRefreshGraceLoggedExtension) == "1"
}

func unixAfterSeconds(start time.Time, seconds int64) (int64, bool) {
	if seconds <= 0 || start.Unix() > (1<<63-1)-seconds {
		return 0, false
	}
	return start.Unix() + seconds, true
}

func resourceFromTokenInfo(info gooauth2.TokenInfo) string {
	extension, ok := info.(gooauth2.ExtendableTokenInfo)
	if !ok {
		return ""
	}
	return strings.TrimSpace(extension.GetExtension().Get(oauthResourceExtension))
}

func hashOAuthToken(raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

type oauthRequestContext struct {
	issuer   string
	resource string
	clientID string
}

type oauthRequestContextKey struct{}

func WithOAuthRequest(ctx context.Context, issuer, resource, clientID string) context.Context {
	return context.WithValue(ctx, oauthRequestContextKey{}, oauthRequestContext{
		issuer:   strings.TrimRight(strings.TrimSpace(issuer), "/"),
		resource: strings.TrimSpace(resource),
		clientID: strings.TrimSpace(clientID),
	})
}

func oauthRequestFromContext(ctx context.Context) oauthRequestContext {
	value, _ := ctx.Value(oauthRequestContextKey{}).(oauthRequestContext)
	return value
}

func oauthResourceFromContext(ctx context.Context) string {
	return oauthRequestFromContext(ctx).resource
}

func oauthClientFromContext(ctx context.Context) string {
	return oauthRequestFromContext(ctx).clientID
}

var _ gooauth2.TokenStore = (*OAuthStore)(nil)
