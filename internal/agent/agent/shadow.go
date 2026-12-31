package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/devices"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/hw"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// shadowMsg is the log message of the device list comparison: one line per
// device (one line in all when neither list has a device). It is fixed, so
// that the lines of every node can be collected with one search.
const shadowMsg = "device list shadow"

// shadowNvidiaWait is how long a comparison waits for Nvidia statistics
// taken after the device read. A variable for tests.
var shadowNvidiaWait = 20 * time.Second

// shadowLimit is when a comparison that has not ended is logged as
// shadowTimeout. A variable for tests.
var shadowLimit = 40 * time.Second

// Values of the line's result.
const (
	shadowEqual       = "equal"           // name, card's vendor, total and the integrated flag are the same
	shadowUnordered   = "equal_unordered" // equal, but so is another device of the list: the order is not proven
	shadowDifferent   = "different"       // differs names what is not
	shadowNoFigure    = "no_figure"       // the rest is equal, but the system gives no total
	shadowOnlyOld     = "only_old"        // the system's own list has no device here
	shadowOnlyNew     = "only_new"        // the engine's list has no device here
	shadowNotCompared = "not_compared"    // the engine's list could not be read; why says it
	shadowTimeout     = "timeout"         // the comparison has not ended: a read of a system file hangs
	shadowSkipped     = "skipped"         // an earlier comparison has not ended
	shadowFailed      = "failed"          // the comparison panicked; why says how
)

// shadowDevices compares the device list just read with the engine's program
// (old, printed as its lines, and the read's error) with the one read from the
// system itself, and logs the result. It decides nothing, changes nothing and
// holds nothing up: it runs beside the agent, one at a time (a driver that
// hangs a read of a system file keeps that one, and no other starts).
//
// Both lists have the raw integrated flag, before --shared-memory: that rule
// reports every Vulkan device as sharing and would hide a difference.
//
// While the engine lists no device, the agent reads again every minute: the
// lines are then logged once, and again only when they change.
func (a *Agent) shadowDevices(ctx context.Context, old []agentproto.Device, printed []devices.Parsed, readErr error) {
	if a.deps.SystemDevices == nil {
		return
	}
	a.mu.Lock()
	busy := a.devShadow
	a.devShadow = true
	backend := a.platform[strings.LastIndex(a.platform, "-")+1:]
	nvidia := false
	for _, g := range a.gpus {
		nvidia = nvidia || g.Vendor == agentproto.VendorNvidia
	}
	a.mu.Unlock()
	old = append([]agentproto.Device(nil), old...)
	say := func(result string, attrs ...any) {
		if a.shadowNews(len(old) == 0, result+fmt.Sprint(attrs...)) {
			a.log.Info(shadowMsg, append([]any{"result", result, "backend", backend}, attrs...)...)
		}
	}
	if busy {
		say(shadowSkipped)
		return
	}
	readAt := time.Now()
	go func() {
		late := time.AfterFunc(shadowLimit, func() { say(shadowTimeout) })
		defer func() {
			if p := recover(); p != nil {
				say(shadowFailed, "why", fmt.Sprint(p))
			}
			late.Stop()
			a.mu.Lock()
			a.devShadow = false
			a.mu.Unlock()
		}()
		if len(old) == 0 && readErr != nil && !errors.Is(readErr, devices.ErrNoDevices) {
			say(shadowNotCompared, "why", readErr)
			return
		}
		st := a.Stats.Snapshot()
		for nvidia && !scrapedSince(st, readAt) && time.Since(readAt) < shadowNvidiaWait {
			if !sleep(ctx, 250*time.Millisecond) {
				return // a new registration reads and compares again
			}
			st = a.Stats.Snapshot()
		}
		list := a.deps.SystemDevices(backend, st.GPUs)
		key := "" // the list without its free memory, which changes all the time
		for _, d := range list {
			key += fmt.Sprint(d.Name, d.PCI, d.TotalMiB, d.SharesSystemMemory, ";")
		}
		if !a.shadowNews(len(old) == 0, "list:"+key) {
			return
		}
		launched := a.Launch.CurrentID() != nil
		for _, row := range compareDevices(old, printed, list) {
			a.log.Info(shadowMsg, append(row, "backend", backend, "launch", launched)...)
		}
	}()
}

// shadowNews reports whether a line is to be logged: always while the engine
// lists devices, else only when key is not that of the last one.
func (a *Agent) shadowNews(noDevice bool, key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !noDevice {
		a.shadowSaid = ""
		return true
	}
	news := a.shadowSaid != key
	a.shadowSaid = key
	return news
}

// scrapedSince reports whether the Nvidia statistics were taken after t. A
// source that is not configured never is; the wait's limit ends that.
func scrapedSince(st agentproto.Stats, t time.Time) bool {
	src := st.Sources[agentproto.SourceNvidia]
	return src.Status == agentproto.SourceOK && src.AgeMS != nil && *src.AgeMS <= time.Since(t).Milliseconds()
}

// compareDevices returns the log attributes of each line. Devices are
// compared by position. Names count positions, so another order shows in the
// vendor of the card that the engine's description names, and for two cards of
// one vendor in the total; the line has both cards' names. Two cards of one
// vendor with the same total can be swapped unseen: shadowUnordered.
// Free memory is only reported, never part of the result: the two lists are
// not read at the same moment.
func compareDevices(old []agentproto.Device, printed []devices.Parsed, list []hw.SystemDevice) [][]any {
	n := max(len(old), len(list))
	if n == 0 {
		return [][]any{{"result", shadowEqual, "index", 0, "count_old", 0, "count_new", 0}}
	}
	var rows [][]any
	for i := range n {
		o := agentproto.Device{TotalMiB: hw.Unknown, FreeMiB: hw.Unknown}
		s := hw.SystemDevice{Device: o, Figure: hw.FigureNone}
		result, differs, card := shadowEqual, []string{}, ""
		if i < len(old) {
			o = old[i]
			if len(printed) == len(old) {
				card = printed[i].Description
			}
		} else {
			result = shadowOnlyNew
		}
		if i < len(list) {
			s = list[i]
		} else {
			result = shadowOnlyOld
		}
		if result == shadowEqual {
			if o.Name != s.Name {
				differs = append(differs, "name")
			}
			if card != "" && devices.VendorOf(card) != s.Vendor {
				differs = append(differs, "card")
			}
			if s.TotalMiB != hw.Unknown && o.TotalMiB != s.TotalMiB {
				differs = append(differs, "total")
			}
			if o.SharesSystemMemory != s.SharesSystemMemory {
				differs = append(differs, "integrated")
			}
			switch {
			case len(differs) > 0:
				result = shadowDifferent
			case s.TotalMiB == hw.Unknown:
				result = shadowNoFigure
			case hasTwin(list, i):
				result = shadowUnordered
			}
		}
		row := []any{"result", result, "index", i, "count_old", len(old), "count_new", len(list),
			"name_old", o.Name, "name_new", s.Name, "total_old_mib", o.TotalMiB, "total_new_mib", s.TotalMiB,
			"free_old_mib", o.FreeMiB, "free_new_mib", s.FreeMiB}
		if o.FreeMiB != hw.Unknown && s.FreeMiB != hw.Unknown {
			row = append(row, "free_diff_mib", s.FreeMiB-o.FreeMiB)
		}
		rows = append(rows, append(row, "integrated_old", o.SharesSystemMemory, "integrated_new", s.SharesSystemMemory,
			"differs", strings.Join(differs, ","), "figure", s.Figure, "pci", s.PCI, "card_old", card, "card_new", s.Model))
	}
	return rows
}

// hasTwin reports whether another device of the list has the vendor, total
// and integrated flag of the i-th.
func hasTwin(list []hw.SystemDevice, i int) bool {
	for j, d := range list {
		if j != i && d.Vendor == list[i].Vendor && d.TotalMiB == list[i].TotalMiB && d.SharesSystemMemory == list[i].SharesSystemMemory {
			return true
		}
	}
	return false
}
