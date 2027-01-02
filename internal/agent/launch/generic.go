package launch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/enginesets"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/placeholder"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/runner"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/modelpath"
)

// Generic launches (agent contract 6.17): role engine, a program of an
// engine set or a container image, with the arguments the request carries.
// Everything after the start (state, lease, watchdog, stop, log, exit,
// re-adoption) is the launch machinery of manager.go.

// Defaults of the generic launch settings.
const (
	DefaultEnginePortMin         = 50100
	DefaultEnginePortMax         = 50199
	DefaultContainerMemMarginMiB = 1024
)

// RunnerContainer is record.Runner of a launch the container runner runs.
const RunnerContainer = "container"

// ContainerKeyPath is {keyfile} inside a container launch: the agent writes
// the key there into the container before it starts (mode 0444, readable by
// an image that runs as another user). It is never a bind of an agent path,
// which the container engine could not see when the agent runs in a
// container itself, and it is not in the container's config.
const ContainerKeyPath = "/potluck-launch/key"

// EngineSets is what the manager needs of the node's engine sets
// (enginesets.Store).
type EngineSets interface {
	// Acquire fetches the set when it is not held and marks it in use.
	// fetched: it was not held, so a fetch was tried, also when it failed.
	Acquire(ctx context.Context, engine, build string, reserveMiB int64) (set enginesets.Set, fetched bool, err error)
	// Hold marks a held set in use (re-adoption); false when not held.
	Hold(engine, build string) bool
	Release(engine, build string)
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// fixedPorts are the ports of contract section 3 a generic launch may not take.
var fixedPorts = map[int]bool{agentproto.PortPotluck: true, agentproto.PortNFS: true, agentproto.PortAgent: true,
	agentproto.PortWorker: true, agentproto.PortProbe: true, agentproto.PortHost: true,
	agentproto.PortNodeExporter: true, agentproto.PortNvidiaExporter: true}

// publishAddr is the address a container's port is published on: the
// configured --container-publish-ip, else the node's own address.
func (m *Manager) publishAddr() string {
	m.mu.Lock()
	ip := m.cfg.ContainerPublishIP
	m.mu.Unlock()
	if ip != "" {
		return ip
	}
	return m.bindAddr()
}

func (m *Manager) runnerFor(rec record) runner.Runner {
	if rec.Runner == RunnerContainer && m.deps.Container != nil {
		return m.deps.Container
	}
	return m.deps.Runner
}

// runners are the manager's runners, its own first.
func (m *Manager) runners() []runner.Runner {
	out := []runner.Runner{m.deps.Runner}
	if m.deps.Container != nil {
		out = append(out, m.deps.Container)
	}
	return out
}

func (m *Manager) holdSet(r *launchRun) {
	if r.rec.Engine == "" || m.deps.Engines == nil || r.holdsSet {
		return
	}
	if m.deps.Engines.Hold(r.rec.Engine, r.rec.EngineBuild) {
		r.holdsSet = true
	}
}

func (m *Manager) releaseSetLocked(r *launchRun) {
	if !r.holdsSet || m.deps.Engines == nil {
		return
	}
	r.holdsSet = false
	m.deps.Engines.Release(r.rec.Engine, r.rec.EngineBuild)
}

// engineReady is a generic launch's readiness: its health path answers
// 2xx, or without one its port accepts a connection. The GET carries the
// launch's own key (read from its key file, so an adopted launch has it too),
// as an engine started with a key may guard every path.
func (m *Manager) engineReady(ctx context.Context, addr, healthPath, keyPath string) bool {
	if healthPath == "" {
		return m.deps.Probe(ctx, addr) == nil
	}
	u := "http://" + addr + healthPath
	key := readKey(keyPath)
	if m.deps.HTTPHealthy != nil {
		return m.deps.HTTPHealthy(ctx, u, key)
	}
	return HTTPHealthy(ctx, u, key)
}

// readKey returns the key in a launch's key file ("" without one).
func readKey(path string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// HTTPHealthy is a GET of url that answers 2xx, with "Authorization: Bearer
// <key>" when key is not empty. The key goes only to that url, the launch's
// own engine; it is never logged.
func HTTPHealthy(ctx context.Context, url, key string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := healthClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode/100 == 2
}

// healthClient never follows a redirect, so the key never leaves the
// engine's own address (a 3xx is not ready).
var healthClient = &http.Client{Transport: ReadyTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func refusePlaceholder(err error) *Refusal {
	var pe *placeholder.Error
	if errors.As(err, &pe) && pe.Outside {
		return refuse(agentproto.ReasonFileOutsideSources, "%v", err)
	}
	return refuse(agentproto.ReasonBadPlaceholder, "%v", err)
}

// startGeneric runs the checks of a generic launch and starts it. The
// order of 6.2 is kept: request shape, busy, paused, release, model source,
// model files, memory, port; then the engine set (fetched if need be) and
// the start. Neither the api key nor a text carrying it is logged or put
// in a message.
func (m *Manager) startGeneric(ctx context.Context, req agentproto.LaunchRequest, entered time.Time) (agentproto.LaunchState, *Refusal) {
	g := req.Generic
	if g == nil {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "role engine needs a generic object")
	}
	if !agentproto.ValidEngineName(g.Engine) || !agentproto.ValidEngineName(g.Build) {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "engine %q and build %q must be [a-z0-9][a-z0-9._-]{0,63}", g.Engine, g.Build)
	}
	container := false
	switch g.Runtime {
	case agentproto.RuntimeProgram:
		if err := agentproto.CheckRelPath(g.Program); err != nil {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "program: %v", err)
		}
		if g.Image != "" {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "runtime program takes no image")
		}
	case agentproto.RuntimeContainer:
		container = true
		if m.deps.Container == nil || (m.deps.ContainerUsable != nil && !m.deps.ContainerUsable()) {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonRuntimeUnsupported, "this agent does not run containers (container_launch is off or no container engine answered)")
		}
		if !agentproto.ImageDigestRE.MatchString(g.Image) {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "image %q is not named by digest (<repo>@sha256:<64 hex>); tags are refused", g.Image)
		}
		if g.Program != "" {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "runtime container takes no program")
		}
	default:
		return agentproto.LaunchState{}, refuse(agentproto.ReasonRuntimeUnsupported, "runtime %q is not %q or %q", g.Runtime, agentproto.RuntimeProgram, agentproto.RuntimeContainer)
	}
	if g.APIKey != "" && !apiKeyRE.MatchString(g.APIKey) {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "api_key must be 16 to 256 letters, digits, '.', '_' or '-'")
	}
	if g.ShmMiB < 0 || (g.ShmMiB > 0 && g.Runtime != agentproto.RuntimeContainer) {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "shm_mib must not be negative and is for runtime container only")
	}
	if g.ExpectMiB < 0 || g.ExpectRAMMiB < 0 {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "expect_mib and expect_ram_mib must not be negative")
	}
	if g.Port != 0 && (g.Port <= 1024 || g.Port > 65535 || fixedPorts[g.Port]) {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "port %d: want 0 (the agent picks) or a port above 1024 that is not one of the agent's own", g.Port)
	}
	if g.HealthPath != "" && (!strings.HasPrefix(g.HealthPath, "/") || strings.ContainsAny(g.HealthPath, " \t\r\n#")) {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "health_path %q must be a path starting with /", g.HealthPath)
	}
	for k := range g.Env {
		if !envNameRE.MatchString(k) {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "env name %q is not a variable name", k)
		}
	}
	if err := placeholder.Check(g.Args, g.Env); err != nil {
		return agentproto.LaunchState{}, refusePlaceholder(err)
	}
	// Every model file the launch names: Files and {file:<rel>}.
	files := append([]string(nil), g.Files...)
	usesModels := false
	keyUsed := false
	for _, t := range allTexts(g) {
		u, _ := placeholder.Scan(t) // checked above
		files = append(files, u.Files...)
		usesModels = usesModels || strings.Contains(t, "{"+placeholder.Models+"}")
		keyUsed = keyUsed || u.Key || u.KeyFile
	}
	if keyUsed && g.APIKey == "" {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonBadPlaceholder, "{key} or {keyfile} is used but the launch has no api_key")
	}
	if container {
		for _, a := range g.Args {
			if u, _ := placeholder.Scan(a); u.Key {
				return agentproto.LaunchState{}, refuse(agentproto.ReasonBadPlaceholder,
					"{key} in the args of a container launch would be in the container's config (docker inspect, Config.Cmd) and its process list: use {keyfile}, the file /potluck-launch/key inside the container. {key} in env is allowed for an engine that reads its key only from a variable, but Config.Env is just as visible to anyone who can inspect containers on this node (who is root-equivalent there anyway)")
			}
		}
	}
	if (len(files) > 0 || usesModels) && (m.cfg.PushOnly || m.cfg.ModelDir == "") {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonFileOutsideSources, "this node has no model sources (its model source is push)")
	}
	for _, f := range files {
		if err := modelpath.Check(f); err != nil {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonFileOutsideSources, "%v", err)
		}
	}

	// 1. busy
	m.mu.Lock()
	if m.cur != nil && busyState(m.cur.state) {
		id, st := m.cur.rec.LaunchID, m.cur.state
		m.mu.Unlock()
		r := refuse(agentproto.ReasonBusy, "launch %s is %s", id, st)
		r.Body.LaunchID = id
		return agentproto.LaunchState{}, r
	}
	m.mu.Unlock()
	gt := m.deps.Gate
	// 2. paused, 3. release
	if gt.Paused() {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonPaused, "the node is paused")
	}
	if req.Release != gt.Release() || !gt.ProgramsReady() {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonReleaseMismatch, "request release %q, agent release %q, programs ready %v", req.Release, gt.Release(), gt.ProgramsReady())
	}
	// 4. model source, 5. model files
	if len(files) > 0 || usesModels {
		if !gt.ModelSourceReachable() {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonModelSourceUnreachable, "the last share probe failed")
		}
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i], _ = modelpath.Join(m.cfg.ModelDir, f)
	}
	if r := m.checkModelFiles(ctx, entered, files, paths); r != nil {
		return agentproto.LaunchState{}, r
	}
	// 6. memory: the device and MemAvailable tests (6.2, 11.2), with the
	// system memory need added to the MemAvailable test.
	var dev agentproto.Device
	haveDev := false
	if m.deps.Device != nil && g.ExpectMiB > 0 {
		dev, haveDev = m.deps.Device()
	}
	ramNeed := g.ExpectRAMMiB
	if g.ExpectMiB > 0 && (!haveDev || TestsSystemMemory(m.cfg.SharedMemory, dev)) {
		ramNeed += g.ExpectMiB
	}
	avail, err := m.memAvailable()
	if err != nil {
		if ramNeed > 0 {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonWouldNotFit, "no memory figure could be read for the expected %d MiB: MemAvailable: %v", ramNeed, err)
		}
		return agentproto.LaunchState{}, refuse(agentproto.ReasonLowMemory, "cannot read MemAvailable: %v", err)
	}
	if avail < req.MinMemAvailableMiB {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonLowMemory, "MemAvailable %d MiB is below the required %d MiB", avail, req.MinMemAvailableMiB)
	}
	if ramNeed > 0 && avail-ramNeed < m.cfg.WatchdogFloorMiB {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonWouldNotFit,
			"MemAvailable %d MiB minus the expected %d MiB leaves less than the watchdog floor of %d MiB", avail, ramNeed, m.cfg.WatchdogFloorMiB)
	}
	if g.ExpectMiB > 0 && haveDev && dev.FreeMiB < g.ExpectMiB {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonWouldNotFit,
			"device %s has %d MiB free, less than the expected %d MiB", dev.Name, dev.FreeMiB, g.ExpectMiB)
	}
	// 8. port
	port := g.Port
	if port == 0 {
		port = m.pickEnginePort(container)
		if port == 0 {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonPortInUse, "no free port in %d-%d", m.cfg.EnginePortMin, m.cfg.EnginePortMax)
		}
	} else if err := m.waitPortFree(ctx, port); err != nil {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonPortInUse, "port %d: %v", port, err)
	} else if err := m.enginePortFree(port, container); err != nil {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonPortInUse, "port %d: %v", port, err)
	}
	// The engine set: held, or fetched now (the node is idle: no launch).
	if m.deps.Engines == nil {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonEngineNotHeld, "this agent holds no engine sets")
	}
	began := m.deps.Clock.Now()
	set, fetched, err := m.deps.Engines.Acquire(ctx, g.Engine, g.Build, ramNeed)
	m.logProgramsStep(req.LaunchID, g.Engine, g.Build, set.Bytes, fetched, m.deps.Clock.Now()-began, err)
	if errors.Is(err, enginesets.ErrNoPlatform) {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonRuntimeUnsupported, "%v", err)
	}
	if err != nil {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonEngineNotHeld, "%v", err)
	}
	held := true
	defer func() {
		if held {
			m.deps.Engines.Release(g.Engine, g.Build)
		}
	}()
	if set.Runtime != g.Runtime {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonEngineNotHeld, "%s/%s is a %s package, not %s", g.Engine, g.Build, set.Runtime, g.Runtime)
	}
	path := ""
	if container {
		if set.Image != g.Image {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonEngineNotHeld, "the image is not the one of %s/%s", g.Engine, g.Build)
		}
	} else {
		var ok bool
		if path, ok = set.Program(g.Program); !ok {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "%s is not a file of %s/%s for this platform", g.Program, g.Engine, g.Build)
		}
	}

	// Placeholders.
	keyPath := ""
	if g.APIKey != "" {
		keyPath = filepath.Join(m.stateDir(), req.LaunchID+".key")
	}
	vals := placeholder.Values{Port: strconv.Itoa(port), Bind: m.bindAddr(), Key: g.APIKey, KeyFile: keyPath}
	if !m.cfg.PushOnly && m.cfg.ModelDir != "" {
		vals.Models = m.cfg.ModelDir
		vals.FilePath = func(rel string) (string, error) {
			if err := modelpath.Check(rel); err != nil {
				return "", err
			}
			return modelpath.Join(m.cfg.ModelDir, rel)
		}
	} else {
		vals.ModelsWhy = "this node has no model sources (its model source is push)"
	}
	if container {
		vals.Bind = "0.0.0.0" // inside the container; the port is published on the node's address
		vals.EngineWhy = "a container launch has no engine folder"
		if keyPath != "" {
			vals.KeyFile = ContainerKeyPath
		}
	} else {
		vals.EngineDir = set.Dir
	}
	args, shown := make([]string, len(g.Args)), make([]string, len(g.Args))
	for i, a := range g.Args {
		if args[i], err = placeholder.Expand(a, vals, false); err != nil {
			return agentproto.LaunchState{}, refusePlaceholder(err)
		}
		shown[i], _ = placeholder.Expand(a, vals, true)
	}
	envMap := map[string]string{}
	if m.cuda() {
		envMap["CUDA_DEVICE_ORDER"] = "PCI_BUS_ID"
	}
	if !container && m.cfg.LibraryPath != "" {
		envMap["LD_LIBRARY_PATH"] = m.cfg.LibraryPath
	}
	for k, v := range g.Env {
		x, err := placeholder.Expand(v, vals, false)
		if err != nil {
			return agentproto.LaunchState{}, refusePlaceholder(fmt.Errorf("env %s: %w", k, err))
		}
		envMap[k] = x
	}
	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)

	// A container's model folder is bound from the container engine's own
	// machine: the agent's path translated to the host side when the agent
	// runs in a container itself. With no host-side source the folder is not
	// bound (Docker would make an empty root-owned folder in its place), and a
	// launch that needs it is refused.
	var binds []runner.Bind
	if container && m.cfg.ModelDir != "" && !m.cfg.PushOnly {
		src, herr := m.hostPath(ctx, m.cfg.ModelDir)
		switch {
		case herr == nil:
			binds = append(binds, runner.Bind{Source: src, Target: m.cfg.ModelDir})
		case len(files) > 0 || usesModels:
			return agentproto.LaunchState{}, refuse(agentproto.ReasonRuntimeUnsupported, "the model folder cannot be given to a container: %v", herr)
		default:
			m.log.Warn("container launch without the model folder: it has no host-side source", "launch_id", req.LaunchID, "err", herr)
		}
	}

	// Replace the previous launch: its log and state files go (the log is
	// kept for the last launch only).
	m.mu.Lock()
	if prev := m.cur; prev != nil {
		os.Remove(prev.rec.LogPath)
		m.removeFiles(prev.rec)
	}
	m.cur = nil
	m.mu.Unlock()
	if err := os.MkdirAll(m.stateDir(), 0o755); err != nil {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "state dir: %v", err)
	}
	if err := os.MkdirAll(m.cfg.LogDir, 0o755); err != nil {
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "log dir: %v", err)
	}
	head := g.Program
	if container {
		head = g.Image
	}
	now := m.deps.Clock.Now()
	rec := record{
		LaunchID: req.LaunchID, Role: req.Role, Label: req.Label, Release: req.Release,
		Port: port, Command: append([]string{head}, shown...), Build: g.Build,
		Unit:      agentproto.LaunchUnitPrefix + req.LaunchID,
		LogPath:   filepath.Join(m.cfg.LogDir, req.LaunchID+".log"),
		ExitPath:  filepath.Join(m.stateDir(), req.LaunchID+".exit"),
		LeasePath: filepath.Join(m.stateDir(), req.LaunchID+".lease"),
		StartedAt: int64(now),
		LeaseTTL:  int64(time.Duration(req.LeaseTTLS * float64(time.Second))),
		KeyPath:   keyPath, Engine: g.Engine, EngineBuild: g.Build, HealthPath: g.HealthPath,
	}
	if container {
		rec.Runner = RunnerContainer
	}
	if keyPath != "" {
		if err := writeKey(keyPath, g.APIKey); err != nil {
			return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "key file: %v", err)
		}
	}
	os.Remove(rec.LogPath)
	os.Remove(rec.ExitPath)
	run := &launchRun{rec: rec, state: agentproto.StateStarting, stateSince: now,
		deadline: now + time.Duration(rec.LeaseTTL), memAvail: avail, lowWater: avail,
		log: &LogFile{Path: rec.LogPath, Cap: m.cfg.LogCap}, holdsSet: true}
	held = false // the run holds the set from here; finishLocked releases it
	if err := writeLease(rec.LeasePath, run.deadline); err != nil {
		removeKey(rec)
		m.releaseSetLocked(run)
		return agentproto.LaunchState{}, refuse(agentproto.ReasonInvalidRequest, "lease file: %v", err)
	}
	m.persist(run)

	spec := runner.Spec{Unit: rec.Unit, Path: path, Args: args, Env: env,
		LogPath: rec.LogPath, ExitPath: rec.ExitPath, OOMScoreAdjust: LaunchOOMScoreAdjust}
	if container {
		spec.Path = ""
		spec.Image = g.Image
		spec.Ports = []int{port}
		spec.BindAddr = m.publishAddr()
		spec.MemoryLimitBytes = (g.ExpectRAMMiB + m.cfg.ContainerMemMarginMiB) << 20
		spec.GPU = true
		spec.ShmBytes = g.ShmMiB << 20
		spec.Mounts = binds
		if keyPath != "" {
			spec.Files = []runner.File{{Path: ContainerKeyPath, Mode: 0o444, Data: []byte(g.APIKey)}}
		}
	}
	rn := m.runnerFor(rec)
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cfg.StartTimeout)
	proc, err := rn.Start(sctx, spec)
	cancel()
	if err != nil {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cfg.StartTimeout)
		if serr := rn.Stop(stopCtx, rec.Unit); serr != nil {
			m.log.Warn("stop after a failed start", "launch_id", rec.LaunchID, "err", redactKey(serr.Error(), g.APIKey))
		}
		cancel()
	}
	m.mu.Lock()
	m.cur = run
	if err != nil {
		// A runner's error can quote the command line (systemd-run does),
		// and the command line can carry the key: it is taken out.
		msg := redactKey(err.Error(), g.APIKey)
		m.log.Error("launch start failed; the text is in the launch's state", "launch_id", rec.LaunchID)
		m.finishLocked(run, runner.Exit{}, agentproto.ExitStartFailed, "could not start: "+msg)
		st := m.stateLocked(run)
		m.mu.Unlock()
		return st, nil
	}
	run.proc = proc
	st := m.stateLocked(run)
	m.mu.Unlock()
	m.log.Info("launch started", "launch_id", rec.LaunchID, "role", rec.Role, "engine", g.Engine, "build", g.Build,
		"runtime", g.Runtime, "port", port)
	return st, nil
}

// hostPath is the container engine's path of p (Deps.HostPath; none: p).
func (m *Manager) hostPath(ctx context.Context, p string) (string, error) {
	if m.deps.HostPath == nil {
		return p, nil
	}
	return m.deps.HostPath(ctx, p)
}

// redactKey replaces every copy of key in s by "{key}".
func redactKey(s, key string) string {
	if key == "" {
		return s
	}
	return strings.ReplaceAll(s, key, "{"+placeholder.Key+"}")
}

// allTexts are the args and env values of a generic spec.
func allTexts(g *agentproto.GenericSpec) []string {
	out := append([]string(nil), g.Args...)
	keys := make([]string, 0, len(g.Env))
	for k := range g.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, g.Env[k])
	}
	return out
}

// enginePortRest is how long a port an exited launch had is passed over.
// Connections the engine closed stay in TIME_WAIT on its port for 60 s. The
// bind test of enginePortFree succeeds then (Go sets SO_REUSEADDR), but an
// engine that does not set it cannot listen.
const enginePortRest = 90 * time.Second

// pickEnginePort returns the first port of the engine range that is free
// (enginePortFree) and that no launch left in the last enginePortRest. When
// every free port was left that recently, it returns the one left longest
// ago; 0 when no port is free. What the agent knows of left ports is in
// memory (m.freed), and after a restart only the last launch's (Recover).
func (m *Manager) pickEnginePort(container bool) int {
	now := m.deps.Clock.Now()
	oldest, oldestAt := 0, time.Duration(0)
	for p := m.cfg.EnginePortMin; p <= m.cfg.EnginePortMax; p++ {
		if fixedPorts[p] || m.enginePortFree(p, container) != nil {
			continue
		}
		m.mu.Lock()
		at, left := m.freed[p]
		m.mu.Unlock()
		if !left || now-at >= enginePortRest {
			return p
		}
		if oldest == 0 || at < oldestAt {
			oldest, oldestAt = p, at
		}
	}
	return oldest
}

// enginePortFree checks that port can be bound on the node's address and on
// every address (0.0.0.0): a program bound to 0.0.0.0 or to 127.0.0.1 by
// other software (a hand-run server, a seed of a release test) takes
// the port too, and a container's port is published by the container
// engine on --container-publish-ip, which may be 0.0.0.0. A container
// launch also checks that publish address.
func (m *Manager) enginePortFree(port int, container bool) error {
	addrs := []string{m.bindAddr(), "0.0.0.0"}
	if container {
		addrs = append(addrs, m.publishAddr())
	}
	seen := map[string]bool{}
	for _, a := range addrs {
		if seen[a] {
			continue
		}
		seen[a] = true
		if err := m.deps.PortFree(a, port); err != nil {
			return err
		}
	}
	return nil
}
