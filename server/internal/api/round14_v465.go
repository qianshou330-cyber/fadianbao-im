package api

import (
	"context"
	"hash/fnv"
	"strings"
	"time"

	"fadianbao/server/internal/models"
)

// SetPrivacyUpdatedHook registers a callback invoked whenever REST updates a user's privacy rules
// (e.g., so MTProto gateway immediately invalidates its per-user privacyCache).
func (s *Server) SetPrivacyUpdatedHook(fn func(uid string)) {
	s.privacyHookMu.Lock()
	s.onPrivacyUpdatedFn = fn
	s.privacyHookMu.Unlock()
}

func (s *Server) notifyPrivacyUpdated(uid string) {
	if uid == "" {
		return
	}
	s.privacyHookMu.RLock()
	fn := s.onPrivacyUpdatedFn
	s.privacyHookMu.RUnlock()
	if fn != nil {
		fn(uid)
	}
}

func evalAPIPrivacyRule(viewer, target *models.User, isContact bool, rule *models.PrivacyRule) bool {
	if rule == nil {
		return true
	}
	if viewer != nil && (viewer.UID == target.UID || models.IsAdminRole(viewer.Role)) {
		return true
	}
	if viewer != nil {
		for _, uid := range rule.BlockUserIDs {
			if uid == viewer.UID {
				return false
			}
		}
		for _, uid := range rule.AllowUserIDs {
			if uid == viewer.UID {
				return true
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(rule.Visibility)) {
	case "nobody":
		return false
	case "contacts":
		return isContact
	default:
		return true
	}
}

// canDiscoverUserByPhone mirrors MTProto's phone discovery privacy enforcement (Round 14 P1).
// Admins and the user themselves are always exempt.
func (s *Server) canDiscoverUserByPhone(ctx context.Context, viewer, target *models.User) bool {
	if target == nil {
		return false
	}
	if viewer != nil && (viewer.UID == target.UID || models.IsAdminRole(viewer.Role)) {
		return true
	}
	if viewer != nil && s.store != nil && s.store.IsBlocked(ctx, target.UID, viewer.UID) {
		return false
	}
	isContact := viewer != nil && s.store != nil &&
		(s.store.IsFriend(ctx, target.UID, viewer.UID) || s.store.IsFriend(ctx, viewer.UID, target.UID))
	rules, err := s.store.GetUserPrivacySettings(ctx, target.UID)
	if err != nil || rules == nil {
		return true
	}
	abpRule, hasABP := rules["addedByPhone"]
	if !hasABP {
		if legacy, ok := rules["addByPhone"]; ok {
			abpRule = legacy
			hasABP = true
		}
	}
	if hasABP {
		if !evalAPIPrivacyRule(viewer, target, isContact, &abpRule) {
			return false
		}
	}
	if phoneRule, ok := rules[models.PrivacyKeyPhoneNumber]; ok {
		if !models.CanViewUserPhone(viewer, target, isContact, &phoneRule) {
			if strings.EqualFold(phoneRule.Visibility, "nobody") {
				if !hasABP || strings.EqualFold(abpRule.Visibility, "nobody") {
					return isContact
				}
			}
		}
	}
	return true
}

// queryMatchedOnlyByPhone reports whether a non-empty user search query matched target ONLY via
// target.Phone (and NOT via target.Username or target.Nickname).
func queryMatchedOnlyByPhone(q string, u *models.User) bool {
	if u == nil {
		return false
	}
	ql := strings.ToLower(strings.TrimSpace(q))
	if ql == "" {
		return false
	}
	if u.Username != "" && strings.Contains(strings.ToLower(u.Username), ql) {
		return false
	}
	if u.Nickname != "" && strings.Contains(strings.ToLower(u.Nickname), ql) {
		return false
	}
	return u.Phone != "" && strings.Contains(strings.ToLower(u.Phone), ql)
}

// attachGroupViewerRights hydrates per-viewer personal mute/banned rights on REST group objects.
func (s *Server) attachGroupViewerRights(ctx context.Context, g *models.Group, viewerUID string) {
	if g == nil || viewerUID == "" || s.store == nil || g.OwnerUID == viewerUID {
		return
	}
	info, err := s.store.GetGroupMemberInfo(ctx, g.GroupID, viewerUID)
	if err != nil || info == nil {
		return
	}
	if info.BannedUntil != nil && !info.BannedUntil.After(time.Now()) {
		return
	}
	g.MyIsMuted = info.IsMuted
	g.MyBannedRights = info.BannedRightsJSON
}

func phoneLockShardIndex(phone string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(phone))
	return h.Sum32() % 256
}
