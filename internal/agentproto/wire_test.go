package agentproto

import (
	"encoding/json"
	"testing"
)

// The exact bytes of the launch messages a current scheduler and a current
// agent exchange. A change here is a change of the wire shape.
func TestLaunchWireBytes(t *testing.T) {
	code, sig, lease, connected := 137, "KILL", 14.5, true
	frac, total, loaded := 0.5, int64(8), int64(4)
	for _, c := range []struct {
		name string
		v    any
		want string
	}{
		{"engine request", LaunchRequest{LaunchID: "ln-1", Role: RoleEngine, Release: "0.1.13", Label: "m", LeaseTTLS: 20, MinMemAvailableMiB: 900,
			Generic: &GenericSpec{Engine: "e", Build: "b", Runtime: RuntimeProgram, Program: "srv", ExpectMiB: 1, ExpectRAMMiB: 2}},
			`{"launch_id":"ln-1","role":"engine","release":"0.1.13","label":"m","lease_ttl_s":20,"min_mem_available_mib":900,"generic":{"engine":"e","build":"b","runtime":"program","program":"srv","expect_mib":1,"expect_ram_mib":2}}`},
		{"no launch", LaunchState{State: StateNone}, `{"state":"none"}`},
		{"running launch", LaunchState{LaunchID: "ln-1", Role: RoleEngine, State: StateReady, Command: []string{"srv"}, LeaseExpiresInS: &lease},
			`{"launch_id":"ln-1","role":"engine","state":"ready","state_age_s":0,"port":0,"command":["srv"],"build":"","uptime_s":0,"load":null,"mem_available_mib":0,"mem_low_water_mib":0,"exit":null,"lease_expires_in_s":14.5}`},
		{"exited launch, every field", LaunchState{LaunchID: "ln-1", Role: RoleEngine, State: StateExited, StateAgeS: 1, Port: 50100, Command: []string{}, Build: "b", UptimeS: 2,
			ClientConnected: &connected, Load: &LoadProgress{Fraction: &frac, BytesTotal: &total, BytesLoaded: &loaded, State: LoadDone}, MemAvailableMiB: 3, MemLowWaterMiB: 4,
			Exit: &ExitInfo{Code: &code, Signal: &sig, Reason: ExitCrashed, Message: "x", AgeS: 5, LogTail: []string{"l"}}, StopReason: ExitWatchdog, StopMessage: "y"},
			`{"launch_id":"ln-1","role":"engine","state":"exited","state_age_s":1,"port":50100,"command":[],"build":"b","uptime_s":2,"client_connected":true,"load":{"fraction":0.5,"bytes_total":8,"bytes_loaded":4,"state":"done"},"mem_available_mib":3,"mem_low_water_mib":4,"exit":{"code":137,"signal":"KILL","reason":"crashed","message":"x","age_s":5,"log_tail":["l"]},"lease_expires_in_s":null,"stop_reason":"watchdog","stop_message":"y"}`},
		{"refusal", LaunchRefusal{Reason: ReasonBusy, Message: "m", LaunchID: "ln-1"}, `{"reason":"busy","message":"m","launch_id":"ln-1"}`},
		{"registration words", RegisterRequest{Capabilities: []string{CapHostLaunch, CapHostDeviceLast}},
			`{"id":"","name":"","agent_release":"","agent_start_id":"","os":"","arch":"","install":"","addr":"","gpus":null,"backends":null,"mem_total_mib":0,"ram_only":false,"model_source":{"kind":""},"programs":null,"launch_id":null,"foreign_processes":null,"capabilities":["host_launch","host_device_last"]}`},
	} {
		b, err := json.Marshal(c.v)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, b, c.want)
		}
	}
}
