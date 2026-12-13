package server

import (
	"context"
	"testing"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newunlocks always goes to the client empty, never null, and the stored list is left as it was.
func TestNewClientProfile_NewUnlocksAlwaysEmpty(t *testing.T) {
	stored := []int64{-6079176325296842000, 1234, int64(evr.ToSymbol("rwd_tag_s1_a_secondary"))}
	for name, unlocks := range map[string][]int64{"stored values": stored, "nil": nil, "empty": {}} {
		profile := &EVRProfile{NewUnlocks: unlocks}
		var before []int64
		if unlocks != nil {
			before = append([]int64{}, unlocks...)
		}
		out := NewClientProfile(context.Background(), profile, &evr.ServerProfile{})
		require.NotNilf(t, out.NewUnlocks, "%s: newunlocks went out null", name)
		assert.Emptyf(t, out.NewUnlocks, "%s: newunlocks went out with values", name)
		assert.Equalf(t, before, profile.NewUnlocks, "%s: the stored list changed", name)
	}
}
