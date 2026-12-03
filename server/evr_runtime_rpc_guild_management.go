package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/heroiclabs/nakama-common/runtime"
)

type GuildGroupUpdateRequest struct {
	GroupID     string         `json:"group_id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	AvatarURL   string         `json:"avatar_url"`
	Open        *bool          `json:"open"`
	Metadata    *GroupMetadata `json:"metadata"`
	// RulesText is the rules shown in-game. nil = leave unchanged; "" = clear.
	RulesText *string `json:"rules_text"`
}

type GuildGroupRolesUpdateRequest struct {
	GroupID string          `json:"group_id"`
	Roles   GuildGroupRoles `json:"roles"`
}

type GuildGroupTransferRequest struct {
	GroupID    string `json:"group_id"`
	NewOwnerID string `json:"new_owner_id"`
}

type GuildGroupLeaveRequest struct {
	GroupID string `json:"group_id"`
}

type GuildGroupDeleteRequest struct {
	GroupID string `json:"group_id"`
}

type DiscordGuildRolesRequest struct {
	GuildID string `json:"guild_id"`
}

type DiscordRoleInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color int    `json:"color"`
}

type DiscordGuildRolesResponse struct {
	Roles []*DiscordRoleInfo `json:"roles"`
}

// guildGroupResponse re-loads the guild group and returns it as a JSON response.
func guildGroupResponse(ctx context.Context, nk runtime.NakamaModule, groupID string) (string, error) {
	gg, err := GuildGroupLoad(ctx, nk, groupID)
	if err != nil {
		return "{}", nil // Non-fatal: the mutation succeeded, just can't return the updated state.
	}
	resp := struct {
		GuildGroup *GuildGroup `json:"guild_group"`
	}{GuildGroup: gg}
	b, err := json.Marshal(resp)
	if err != nil {
		return "{}", nil
	}
	return string(b), nil
}

// saveGroupMetadata persists a guild's metadata. It is a variable so a test can
// drive GuildGroupUpdateRPC without a database; production always uses the
// default, which needs the real runtime module for its *sql.DB.
var saveGroupMetadata = func(ctx context.Context, nk runtime.NakamaModule, groupID string, md *GroupMetadata) error {
	_nk, ok := nk.(*RuntimeGoNakamaModule)
	if !ok {
		return errors.New("nakama module has no database")
	}
	return GroupMetadataSave(ctx, _nk.db, groupID, md)
}

// inheritanceFiltersProvided reports whether the request's metadata carries a
// suspension_inheritance_filters key at all, which the decoded struct cannot say:
// an omitted map and an explicit null decode alike.
func inheritanceFiltersProvided(payload string) bool {
	var probe struct {
		Metadata *struct {
			Filters json.RawMessage `json:"suspension_inheritance_filters"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(payload), &probe); err != nil || probe.Metadata == nil {
		return false
	}
	return probe.Metadata.Filters != nil
}

// retainedInheritanceFilters returns the stored filters whose source is still one
// of the guild's inheritance links. A filter for a source that is no longer
// linked has nothing to narrow, and carrying it would fail validation.
func retainedInheritanceFilters(stored map[string]SuspensionInheritanceFilter, linked []string) map[string]SuspensionInheritanceFilter {
	var kept map[string]SuspensionInheritanceFilter
	for src, f := range stored {
		if slices.Contains(linked, src) {
			if kept == nil {
				kept = make(map[string]SuspensionInheritanceFilter, len(stored))
			}
			kept[src] = f
		}
	}
	return kept
}

func GuildGroupUpdateRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupUpdateRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" {
		return "", runtime.NewError("group_id is required", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if !canManageGuild(ctx, logger, nk, guildPermissionSourceOrNil(), gg, userID) {
		return "", runtime.NewError("permission denied: only a guild admin can update the guild", 7)
	}

	// Everything in the request is checked before the first write, so a request
	// that is refused changes nothing.
	if req.Metadata != nil {
		req.Metadata.GuildID = gg.GuildID
		req.Metadata.OwnerID = gg.OwnerID
		// req.Metadata replaces the stored metadata whole. A client that does not
		// send the filters keeps the stored ones; sending them, even empty or null,
		// replaces them.
		if !inheritanceFiltersProvided(payload) {
			req.Metadata.SuspensionInheritanceFilters = retainedInheritanceFilters(gg.SuspensionInheritanceFilters, req.Metadata.SuspensionInheritanceGroupIDs)
		}
		if err := req.Metadata.ValidateSuspensionInheritanceFilters(); err != nil {
			return "", runtime.NewError(err.Error(), 3)
		}
	}
	changed, err := applyRulesTextUpdate(gg, &req)
	if err != nil {
		return "", runtime.NewError(err.Error(), 3)
	}

	// The metadata is written first: it is the one write that can still be
	// refused after the checks above, because it is validated again against the
	// value stored now, under the guild's lock. A refusal then changes nothing.
	if req.Metadata != nil {
		// The request replaces the stored metadata whole, as it always has, but
		// under the guild's lock and against the value stored now: the server-owned
		// keys and the inheritance filters a client did not send are taken from it,
		// not from the copy read before the checks above.
		sent := *req.Metadata
		filtersSent := inheritanceFiltersProvided(payload)
		var invalid error
		if _, err := guildMetadataUpdate(ctx, nk, req.GroupID, func(md *GroupMetadata) error {
			next := sent
			next.GuildID = md.GuildID
			next.OwnerID = md.OwnerID
			if !filtersSent {
				next.SuspensionInheritanceFilters = retainedInheritanceFilters(md.SuspensionInheritanceFilters, next.SuspensionInheritanceGroupIDs)
			}
			if invalid = next.ValidateSuspensionInheritanceFilters(); invalid != nil {
				return invalid
			}
			*md = next
			return nil
		}); err != nil {
			if invalid != nil {
				return "", runtime.NewError(invalid.Error(), 3)
			}
			return "", runtime.NewError("failed to save metadata", 13)
		}
	}

	if update := buildGroupUpdateInput(gg, &req); update != nil {
		if err := nk.GroupUpdate(ctx, req.GroupID, SystemUserID, update.Name, "", update.LangTag, update.Description, update.AvatarURL, update.Open, nil, int(gg.Group.MaxCount)); err != nil {
			return "", runtime.NewError("failed to update group", 13)
		}
	}

	if changed {
		if err := StorableWrite(ctx, nk, ServiceSettings().DiscordBotUserID, gg.State); err != nil {
			logger.WithField("error", err).Error("Failed to save guild rules text")
			return "", runtime.NewError("failed to save rules", 13)
		}
		// gg's metadata was read before the write above; keep the registry's.
		if registry := guildMetadataRegistry(); registry != nil {
			registry.AddKeepingMetadata(gg)
		}
		logger.WithFields(map[string]interface{}{
			"op":         "guild/group/update",
			"user_id":    userID,
			"group_id":   req.GroupID,
			"rules_text": *req.RulesText,
		}).Info("Guild rules text updated")
	}

	return guildGroupResponse(ctx, nk, req.GroupID)
}

func GuildGroupRolesUpdateRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupRolesUpdateRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" {
		return "", runtime.NewError("group_id is required", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if !canManageGuild(ctx, logger, nk, guildPermissionSourceOrNil(), gg, userID) {
		return "", runtime.NewError("permission denied: only a guild admin can update roles", 7)
	}

	if _, err := guildMetadataUpdate(ctx, nk, req.GroupID, func(md *GroupMetadata) error {
		md.RoleMap = req.Roles
		return nil
	}); err != nil {
		return "", runtime.NewError("failed to save role map", 13)
	}

	return guildGroupResponse(ctx, nk, req.GroupID)
}

func GuildGroupTransferOwnershipRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupTransferRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" || req.NewOwnerID == "" {
		return "", runtime.NewError("group_id and new_owner_id are required", 3)
	}

	if req.NewOwnerID == userID {
		return "", runtime.NewError("cannot transfer ownership to yourself", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	oldOwnerID := gg.OwnerID

	if !gg.IsOwner(userID) {
		isGlobalOp, checkErr := isGlobalOperator(ctx, nk, userID)
		if checkErr != nil || !isGlobalOp {
			return "", runtime.NewError("permission denied: only guild owner can transfer ownership", 7)
		}
	}

	// Verify the new owner is a member of the group.
	members, _, err := nk.GroupUsersList(ctx, req.GroupID, 100, nil, "")
	if err != nil {
		return "", runtime.NewError("failed to list group members", 13)
	}
	found := false
	for _, m := range members {
		if m.User.Id == req.NewOwnerID {
			found = true
			break
		}
	}
	if !found {
		return "", runtime.NewError("new owner must be a member of the group", 3)
	}

	// Promote the new owner to superadmin (state 0). Each call promotes by one
	// level (member→admin→superadmin), so we may need up to two calls.
	for i := 0; i < 2; i++ {
		if err := nk.GroupUsersPromote(ctx, SystemUserID, req.GroupID, []string{req.NewOwnerID}); err != nil {
			return "", runtime.NewError("failed to promote new owner", 13)
		}
	}

	// Demote the old owner from superadmin to admin.
	if oldOwnerID != "" && oldOwnerID != req.NewOwnerID {
		if err := nk.GroupUsersDemote(ctx, SystemUserID, req.GroupID, []string{oldOwnerID}); err != nil {
			logger.WithFields(map[string]interface{}{"old_owner_id": oldOwnerID, "group_id": req.GroupID, "error": err}).Warn("Failed to demote old owner in group")
		}
	}

	// Update the owner in metadata.
	if _, err := guildMetadataUpdate(ctx, nk, req.GroupID, func(md *GroupMetadata) error {
		md.OwnerID = req.NewOwnerID
		return nil
	}); err != nil {
		return "", runtime.NewError("failed to update owner in metadata", 13)
	}

	return guildGroupResponse(ctx, nk, req.GroupID)
}

func GuildGroupLeaveRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupLeaveRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" {
		return "", runtime.NewError("group_id is required", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if gg.IsOwner(userID) {
		return "", runtime.NewError("guild owner cannot leave; transfer ownership first", 9)
	}

	account, err := nk.AccountGetId(ctx, userID)
	if err != nil {
		return "", runtime.NewError("failed to get account", 13)
	}

	if err := nk.GroupUserLeave(ctx, req.GroupID, userID, account.User.Username); err != nil {
		return "", runtime.NewError("failed to leave group", 13)
	}

	return "{}", nil
}

func GuildGroupDeleteRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildGroupDeleteRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GroupID == "" {
		return "", runtime.NewError("group_id is required", 3)
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if !gg.IsOwner(userID) {
		isGlobalOp, checkErr := isGlobalOperator(ctx, nk, userID)
		if checkErr != nil || !isGlobalOp {
			return "", runtime.NewError("permission denied: only guild owner can delete the guild", 7)
		}
	}

	if err := nk.GroupDelete(ctx, req.GroupID); err != nil {
		return "", runtime.NewError("failed to delete group", 13)
	}

	return "{}", nil
}

func (h *RPCHandler) GuildDiscordRolesRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req DiscordGuildRolesRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		return "", runtime.NewError("invalid request payload", 3)
	}
	if req.GuildID == "" {
		return "", runtime.NewError("guild_id is required", 3)
	}

	groupID := h.GuildIDToGroupID(req.GuildID)
	if groupID == "" {
		return "", runtime.NewError("guild not found", 5)
	}

	gg, err := GuildGroupLoad(ctx, nk, groupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	if !canManageGuild(ctx, logger, nk, guildPermissionSourceOrNil(), gg, userID) {
		return "", runtime.NewError("permission denied: only a guild admin can fetch discord roles", 7)
	}

	if h.dg == nil {
		return "", runtime.NewError("discord session unavailable", 13)
	}

	dgRoles, err := h.dg.GuildRoles(req.GuildID)
	if err != nil {
		return "", runtime.NewError("failed to fetch discord roles", 13)
	}

	roles := make([]*DiscordRoleInfo, 0, len(dgRoles))
	for _, r := range dgRoles {
		roles = append(roles, &DiscordRoleInfo{
			ID:    r.ID,
			Name:  r.Name,
			Color: r.Color,
		})
	}

	resp := DiscordGuildRolesResponse{Roles: roles}
	b, err := json.Marshal(resp)
	if err != nil {
		return "", runtime.NewError("failed to marshal response", 13)
	}
	return string(b), nil
}

func isGlobalOperator(ctx context.Context, nk runtime.NakamaModule, userID string) (bool, error) {
	groups, _, err := nk.UserGroupsList(ctx, userID, 100, nil, "")
	if err != nil {
		return false, err
	}
	for _, ug := range groups {
		if ug.Group.Name == GroupGlobalOperators {
			return true, nil
		}
	}
	return false, nil
}

type groupUpdateInput struct {
	Name        string
	LangTag     string
	Description string
	AvatarURL   string
	Open        bool
}

func buildGroupUpdateInput(gg *GuildGroup, req *GuildGroupUpdateRequest) *groupUpdateInput {
	if gg == nil || gg.Group == nil || req == nil {
		return nil
	}

	// Only pass fields that are explicitly provided in the request.
	// GroupUpdate treats empty strings as "field not updated", so we leave
	// unchanged fields empty to avoid overwriting concurrent modifications.
	input := &groupUpdateInput{
		Open: gg.Group.Open.GetValue(),
	}

	changed := false
	if req.Name != "" {
		input.Name = req.Name
		changed = true
	}
	if req.Description != "" {
		input.Description = req.Description
		changed = true
	}
	if req.AvatarURL != "" {
		input.AvatarURL = req.AvatarURL
		changed = true
	}
	if req.Open != nil {
		input.Open = *req.Open
		changed = true
	}

	if !changed {
		return nil
	}
	return input
}
