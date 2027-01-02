package agentproto

import (
	"encoding/json"
	"strings"
	"testing"
)

// CR-9 adds optional fields only. A body built without them must not name
// them (it is then byte for byte what release 0.1.0 sends), and a release
// 0.1.0 body, which has none of them, must decode to their zero values.
func TestCR9FieldsAreOptionalOnTheWire(t *testing.T) {
	lid := "ln-1"
	reg := RegisterRequest{ID: "02:00:00:00:00:01", LaunchID: &lid}
	reg.FillEmpty()
	for name, v := range map[string]any{
		"registration":   reg,
		"heartbeat":      Heartbeat{AgentStartID: "s1", Devices: []Device{}},
		"launch request": LaunchRequest{LaunchID: lid, Role: RoleEngine, Generic: &GenericSpec{Engine: "e", Build: "b", Runtime: RuntimeProgram}},
		"launch state":   LaunchState{LaunchID: lid, Role: RoleEngine, State: StateStopping},
	} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"watchdog_floor_mib", "expect_mib", "stop_reason", "stop_message"} {
			if strings.Contains(string(b), f) {
				t.Errorf("%s without the CR-9 fields still names %s: %s", name, f, b)
			}
		}
	}

	// A release 0.1.0 state body, as the contract shows it.
	var st LaunchState
	if err := json.Unmarshal([]byte(`{"launch_id":"ln-1","role":"worker","state":"stopping","exit":null,"lease_expires_in_s":14}`), &st); err != nil ||
		st.StopReason != "" || st.StopMessage != "" {
		t.Fatalf("0.1.0 launch state: %+v %v", st, err)
	}

	// The expected figures are sent when set.
	b, _ := json.Marshal(LaunchRequest{LaunchID: lid, Role: RoleEngine, Generic: &GenericSpec{ExpectMiB: 6200, ExpectRAMMiB: 900}})
	for _, f := range []string{`"expect_mib":6200`, `"expect_ram_mib":900`} {
		if !strings.Contains(string(b), f) {
			t.Fatalf("%s not sent: %s", f, b)
		}
	}
	if LaunchRefusalStatus[ReasonWouldNotFit] != 409 {
		t.Fatalf("would_not_fit answers %d, want 409", LaunchRefusalStatus[ReasonWouldNotFit])
	}
}
