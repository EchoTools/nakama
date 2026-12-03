package server

import (
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// capThenFilter runs a set through the two steps processRemoteLogSets takes, in
// the same order: the payload cap (which logs a truncation), then the filter.
func capThenFilter(logs []string) []string {
	return filterRemoteLogs(applyRemoteLogCaps(zap.NewNop(), "test", logs))
}

// An equip logged after many previews must survive: the previews are filtered
// out, and there is no entry cap for them to fill.
func TestCapThenFilter_EquipAfterManyPreviewsSurvives(t *testing.T) {
	const previews = 100
	logs := make([]string, 0, previews+1)
	for i := 0; i < previews; i++ {
		logs = append(logs, fmt.Sprintf(`{"message":"Customization Item Preview","item":%d}`, i))
	}
	equip := `{"message_type":"CUSTOMIZATION_METRICS_PAYLOAD","[event_type]":"item_equipped","[item_name]":"rwd_tag_0001"}`
	logs = append(logs, equip)

	got := capThenFilter(logs)
	if len(got) != 1 || got[0] != equip {
		t.Fatalf("capThenFilter kept %d entries, want only the equip: %v", len(got), got)
	}
}

func TestCapThenFilter_PayloadCapApplies(t *testing.T) {
	big := `{"message":"kept","pad":"` + strings.Repeat("x", maxRemoteLogPayload/2) + `"}`
	if got := capThenFilter([]string{big, big, big}); len(got) != 1 {
		t.Fatalf("capThenFilter kept %d entries, want 1", len(got))
	}
}
