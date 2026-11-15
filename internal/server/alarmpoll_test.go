package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mattiaswal/koll/internal/server"
)

type alarmsReply struct {
	Seq    int
	Alarms map[string][]struct{ Severity, Text string }
}

func getAlarms(t *testing.T, s http.Handler) alarmsReply {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/alarms", nil))
	var r alarmsReply
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &r) != nil {
		t.Fatalf("GET /api/alarms: %d %s", rec.Code, rec.Body)
	}
	return r
}

// Between full reads, an alarm that is raised or cleared on a device is
// picked up by the poll, and only then does the number a page watches
// change.
func TestAlarmPoll(t *testing.T) {
	var s *server.Server
	s, n, ids := demo(t)
	ctx := t.Context()

	s.PollAlarmsOnce(ctx)
	before := getAlarms(t, s)
	if len(before.Alarms[ids["core1"]]) != 6 {
		t.Fatalf("core1 starts with %d alarms, want 6", len(before.Alarms[ids["core1"]]))
	}
	// Nothing has happened, so another round changes nothing.
	s.PollAlarmsOnce(ctx)
	if again := getAlarms(t, s); again.Seq != before.Seq {
		t.Fatalf("seq went from %d to %d with no alarm changed", before.Seq, again.Seq)
	}

	dev(n, "core1").Alarms = map[string]string{"critical": "Power supply 2 failed"}
	if stale := getAlarms(t, s); stale.Seq != before.Seq {
		t.Fatal("the alarms changed without a poll")
	}
	s.PollAlarmsOnce(ctx)
	after := getAlarms(t, s)
	core1 := after.Alarms[ids["core1"]]
	if after.Seq == before.Seq || len(core1) != 7 || core1[0].Severity != "critical" {
		t.Fatalf("after the alarm was raised: seq %d to %d, core1 %+v", before.Seq, after.Seq, core1)
	}
	if len(after.Alarms[ids["core2"]]) != 6 {
		t.Errorf("core2 changed too: %+v", after.Alarms[ids["core2"]])
	}

	// The topology has it as well, without a refresh.
	var topo alarmTopo
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/topology", nil))
	json.Unmarshal(rec.Body.Bytes(), &topo)
	for _, node := range topo.Nodes {
		if node.Label == "core1" && len(node.Info.Alarms) != 7 {
			t.Errorf("topology has %d alarms on core1, want 7", len(node.Info.Alarms))
		}
	}

	dev(n, "core1").Alarms = nil
	s.PollAlarmsOnce(ctx)
	if cleared := getAlarms(t, s); len(cleared.Alarms[ids["core1"]]) != 6 || cleared.Seq == after.Seq {
		t.Fatalf("after the alarm cleared: %+v", cleared.Alarms[ids["core1"]])
	}
}
