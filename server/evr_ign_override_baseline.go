package server

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/bwmarrin/discordgo"
	"go.uber.org/zap"
)

// overrideBaselineNick reads the player's in-game name in a guild as Discord
// holds it now, for use as the baseline of an override set at this moment. An
// empty result with a nil error means no baseline can be read here; the first
// sync records one instead.
func overrideBaselineNick(session *discordgo.Session, guildID, discordID string) (string, error) {
	if guildID == "" || discordID == "" {
		return "", nil
	}
	if session == nil {
		return "", errors.New("discord session unavailable")
	}
	member, err := session.GuildMember(guildID, discordID)
	if err != nil {
		return "", err
	}
	return InGameName(member), nil
}

// recordOverrideNick stores memberNick as the baseline of an unlocked override
// that has none, retrying on a version conflict. It returns the profile the caller
// continues with. A record that already has a baseline, a locked override and a
// plain name are returned unchanged, with no write.
func (d *DiscordIntegrator) recordOverrideNick(ctx context.Context, logger *zap.Logger, profile *EVRProfile, groupID, memberNick string) (*EVRProfile, error) {
	if profile.GetGroupIGNData(groupID).WithOverrideNick(memberNick).OverrideNick == "" {
		return profile, nil
	}

	mu, _ := d.ignSyncMu.LoadOrStore(profile.ID(), &sync.Mutex{})
	mu.Lock()
	defer mu.Unlock()

	const maxRetries = 3
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			var err error
			profile, err = EVRProfileLoad(ctx, d.nk, profile.ID())
			if err != nil {
				return nil, fmt.Errorf("error reloading EVR profile for override baseline: %w", err)
			}
		}
		ign := profile.GetGroupIGNData(groupID)
		next := ign.WithOverrideNick(memberNick)
		if next.OverrideNick == ign.OverrideNick {
			return profile, nil
		}
		profile.SetGroupIGNData(groupID, next)
		err := EVRProfileUpdate(ctx, d.nk, profile.ID(), profile)
		if err == nil {
			logger.Info("Recorded IGN override baseline", zap.String("user_id", profile.ID()), zap.String("group_id", groupID))
			return profile, nil
		}
		if !isVersionConflictError(err) || attempt == maxRetries-1 {
			logger.Error("Error recording IGN override baseline", zap.String("user_id", profile.ID()), zap.String("group_id", groupID), zap.Error(err))
			return nil, fmt.Errorf("error recording IGN override baseline: %w", err)
		}
	}
	return profile, nil
}
