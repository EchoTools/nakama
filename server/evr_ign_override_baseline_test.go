package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Baseline rule for unlocked overrides. An override holds the name while the
// player's Discord nickname is still the one it had when the override was set.
// When the nickname changes, the override is released and the sync writes the
// nickname. A locked override is unaffected. A record with no baseline (every
// record that exists before this rule) is recorded on its first sync, so it
// frees its player on the next nickname change.

// StorageIndexList lets handleMemberUpdate reach the display-name owner search
// in the fixture. The fixture has no other owner, so the search returns nothing.
func (m *memberUpdateTestModule) StorageIndexList(_ context.Context, _, _, _ string, _ int, _ []string, _ string) (*api.StorageObjects, string, error) {
	return &api.StorageObjects{}, "", nil
}

func TestWithOverrideNickRecordsBaselineForUnlockedOverride(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		ign        GroupInGameName
		memberNick string
		want       string
	}{
		{
			// The empty-baseline case: a record that exists today. The sync
			// records the current nickname so the next change frees the player.
			name:       "unlocked override with no baseline records the nick",
			ign:        GroupInGameName{GroupID: memberWriteGroupID, DisplayName: "Kestrel", IsOverride: true},
			memberNick: "Steady",
			want:       "Steady",
		},
		{
			// An existing baseline is never overwritten by a later sync.
			name:       "existing baseline is not overwritten",
			ign:        GroupInGameName{DisplayName: "Kestrel", IsOverride: true, OverrideNick: "Old"},
			memberNick: "Steady",
			want:       "Old",
		},
		{
			name:       "locked override records nothing",
			ign:        GroupInGameName{DisplayName: "Kestrel", IsOverride: true, IsLocked: true},
			memberNick: "Steady",
			want:       "",
		},
		{
			name:       "plain name records nothing",
			ign:        GroupInGameName{DisplayName: "Kestrel"},
			memberNick: "Steady",
			want:       "",
		},
		{
			name:       "override with no name records nothing",
			ign:        GroupInGameName{IsOverride: true},
			memberNick: "Steady",
			want:       "",
		},
		{
			// An unknown nickname is never recorded as a baseline.
			name:       "empty nick records nothing",
			ign:        GroupInGameName{DisplayName: "Kestrel", IsOverride: true},
			memberNick: "",
			want:       "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.ign.WithOverrideNick(tc.memberNick).OverrideNick; got != tc.want {
				t.Errorf("WithOverrideNick(%q).OverrideNick = %q, want %q (ign=%+v)", tc.memberNick, got, tc.want, tc.ign)
			}
		})
	}
}

// seedOverrideProfile replaces the fixture's stored profile with one whose
// in-game name for the fixture's guild group is ign.
func seedOverrideProfile(t *testing.T, f *memberUpdateFixture, ign GroupInGameName) {
	t.Helper()

	ign.GroupID = memberWriteGroupID
	profile := &EVRProfile{
		ActiveGroupID: memberWriteOtherID,
		InGameNames:   map[string]GroupInGameName{memberWriteGroupID: ign},
	}
	b, err := json.Marshal(profile)
	require.NoError(t, err)
	f.m.seedObject(memberWriteUserID, StorageCollectionEVRProfile, StorageKeyEVRProfile, string(b))
}

// loadGroupIGN reads back the fixture player's in-game name for the guild group.
func loadGroupIGN(t *testing.T, f *memberUpdateFixture) GroupInGameName {
	t.Helper()

	p, err := EVRProfileLoad(context.Background(), f.m, memberWriteUserID)
	require.NoError(t, err)
	return p.GetGroupIGNData(memberWriteGroupID)
}

// TestOverrideBaseline_FirstSyncRecordsNickAndKeepsName is the case for a record
// that exists today: an unlocked override with no baseline. The first member
// update keeps the name and records the player's current nickname as the baseline.
func TestOverrideBaseline_FirstSyncRecordsNickAndKeepsName(t *testing.T) {
	f := newMemberUpdateFixture(t, memberWriteOtherID)
	seedOverrideProfile(t, f, GroupInGameName{DisplayName: "Kestrel", IsOverride: true})

	require.NoError(t, f.d.handleMemberUpdate(zap.NewNop(), nil, f.event))

	got := loadGroupIGN(t, f)
	require.Equal(t, "Kestrel", got.DisplayName, "the override name must hold on the first sync")
	require.True(t, got.IsOverride, "the override must not be released before the nickname changes")
	require.Equal(t, memberWriteIGN, got.OverrideNick, "the first sync must record the current nickname as the baseline")
}

// TestOverrideBaseline_NickChangeReleasesOverride: the player changes their
// Discord nickname after the baseline is set. The override is released and the
// new nickname is written as the in-game name.
func TestOverrideBaseline_NickChangeReleasesOverride(t *testing.T) {
	f := newMemberUpdateFixture(t, memberWriteOtherID)
	seedOverrideProfile(t, f, GroupInGameName{DisplayName: "Kestrel", IsOverride: true, OverrideNick: memberWriteIGN})
	f.event.Member.Nick = "RenamedNick"

	require.NoError(t, f.d.handleMemberUpdate(zap.NewNop(), nil, f.event))

	got := loadGroupIGN(t, f)
	require.Equal(t, "RenamedNick", got.DisplayName, "a changed nickname must be written as the in-game name")
	require.False(t, got.IsOverride, "a changed nickname must release the override")
}

// TestOverrideBaseline_UnchangedNickHoldsOverride: a member update that leaves
// the nickname as it was must not release the override.
func TestOverrideBaseline_UnchangedNickHoldsOverride(t *testing.T) {
	f := newMemberUpdateFixture(t, memberWriteOtherID)
	seedOverrideProfile(t, f, GroupInGameName{DisplayName: "Kestrel", IsOverride: true, OverrideNick: memberWriteIGN})

	require.NoError(t, f.d.handleMemberUpdate(zap.NewNop(), nil, f.event))

	got := loadGroupIGN(t, f)
	require.Equal(t, "Kestrel", got.DisplayName, "an unchanged nickname must not overwrite the override")
	require.True(t, got.IsOverride, "an unchanged nickname must not release the override")
}
