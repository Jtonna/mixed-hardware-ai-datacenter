package logship

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// The agent's line about a launch goes under that launch, marked with the
// agent's unit name; every other line stays the agent's.
func TestAgentLineGoesUnderItsLaunch(t *testing.T) {
	const lid = "ln-1-7-12"
	launch := Key{Source: agentproto.LogSourceLaunch, LaunchID: lid}
	for _, c := range []struct {
		name string
		log  func(l *slog.Logger)
		want Key
		msg  string
	}{
		{"on the record", func(l *slog.Logger) { l.Info("launch ready", "launch_id", lid) }, launch, "launch ready launch_id=" + lid},
		{"from With", func(l *slog.Logger) { l.With("launch_id", lid).Info("launch ready", "n", 1) }, launch, "launch ready launch_id=" + lid + " n=1"},
		{"from With, then a group", func(l *slog.Logger) { l.With("launch_id", lid).WithGroup("g").Info("x", "n", 1) }, launch, "x launch_id=" + lid + " g.n=1"},
		{"no id", func(l *slog.Logger) { l.Info("registered") }, AgentKey, "registered"},
		{"in a group", func(l *slog.Logger) { l.WithGroup("g").Info("x", "launch_id", lid) }, AgentKey, "x g.launch_id=" + lid},
		{"in a group value", func(l *slog.Logger) { l.Info("x", slog.Group("g", "launch_id", lid)) }, AgentKey, "x g.launch_id=" + lid},
		{"empty id", func(l *slog.Logger) { l.Info("x", "launch_id", "") }, AgentKey, `x launch_id=""`},
		{"id the route refuses", func(l *slog.Logger) { l.Info("x", "launch_id", "a/b") }, AgentKey, "x launch_id=a/b"},
		{"id too long", func(l *slog.Logger) { l.Info("x", "launch_id", strings.Repeat("a", 129)) }, AgentKey, "x launch_id=" + strings.Repeat("a", 129)},
		{"still filtered", func(l *slog.Logger) {
			l.Error("could not start: server --tag planted", "launch_id", lid, "err", "dial 192.0.2.7:50050")
		}, launch, `could not start (the text is in the launch's state) launch_id=` + lid + ` err="dial [address]"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := New(Config{Now: func() time.Duration { return 0 }})
			s.Registered(testNode, testObj(1), T0.UnixMilli(), 0, 0)
			c.log(slog.New(NewHandler(slog.NewTextHandler(io.Discard, nil), s)))
			k, lines, _, ok := s.Ring().Take(1<<20, estimate(8192))
			if !ok || len(lines) != 1 || k != c.want || lines[0].Msg != c.msg {
				t.Fatalf("%v %+v, want %v %q", k, lines, c.want, c.msg)
			}
			unit := ""
			if k.LaunchID != "" {
				unit = agentproto.AgentUnitName
			}
			if lines[0].Unit != unit {
				t.Fatalf("unit %q, want %q", lines[0].Unit, unit)
			}
		})
	}
}

// Potluck's own handler does not move a line that names a launch.
func TestSchedulerLineKeepsItsSource(t *testing.T) {
	s := New(Config{Now: func() time.Duration { return 0 }})
	s.Registered(testNode, testObj(1), T0.UnixMilli(), 0, 0)
	key := Key{Source: agentproto.LogSourceScheduler}
	slog.New(NewHandlerKey(slog.NewTextHandler(io.Discard, nil), s, key)).Info("load step", "launch_id", "ln-1", "instance_key", "in-1-2")
	if k, lines, _, _ := s.Ring().Take(1<<20, estimate(8192)); k != key || lines[0].Unit != "" || lines[0].InstanceKey != "in-1-2" {
		t.Fatalf("%v %+v", k, lines)
	}
}

// Launches that are tried again and again while Potluck is away: the ring
// stays within its bound and keeps no queue of a launch without lines.
func TestManyLaunchesWhilePotluckIsAway(t *testing.T) {
	s := New(Config{Now: func() time.Duration { return 0 }, BufferBytes: 100 << 10})
	s.Registered(testNode, testObj(1), T0.UnixMilli(), 0, 0)
	log := slog.New(NewHandler(slog.NewTextHandler(io.Discard, nil), s))
	for i := range 20_000 {
		log.Warn("load step", "step", "programs", "launch_id", fmt.Sprintf("ln-%d", i), "outcome", "failed")
		log.Info("registered")
	}
	checkRing(t, s.Ring(), 2)
	if s.Ring().DroppedTotal() == 0 {
		t.Fatal("the ring was never full")
	}
}

// The line that says how many lines were dropped is the agent's own: under
// source=launch it has the agent's unit name too, so that it is not taken for
// a launch's output. It speaks of launches: the count can be another one's.
func TestDroppedLineUnderALaunchIsTheAgents(t *testing.T) {
	for _, c := range []struct {
		k    Key
		of   string
		unit any
	}{{launchKey(1), "launches", agentproto.AgentUnitName}, {AgentKey, "this source", nil}, {JournalKey, "this source", nil}} {
		s := New(Config{Now: func() time.Duration { return 0 }})
		s.Registered(testNode, testObj(1), T0.UnixMilli(), 0, 0)
		s.Dropped(c.k, 3)
		s.Add(c.k, Line{Msg: "output"})
		b := s.take(s.conf.Load())
		var said, line map[string]any
		json.Unmarshal(b.chunks[0].lines[0], &said)
		json.Unmarshal(b.chunks[0].lines[1], &line)
		if b.key != c.k || !strings.Contains(msgOf(said), "3 lines of "+c.of+" were dropped") || said["unit"] != c.unit {
			t.Errorf("%v: %v", c.k, said)
		}
		if msgOf(line) != "output" || line["unit"] != nil {
			t.Errorf("%v: %v", c.k, line)
		}
	}
}
