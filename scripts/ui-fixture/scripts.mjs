// The script editor's fixture (views/profiles/script.js), served by
// ui-fixture-server.mjs with --scripts. Generic names only.
//
//   scriptEntries()   GET /api/profiles rows   scriptSpecs()  GET /api/config profiles
//   enginesDoc()      GET /api/engines
//   checkAnswer(b)    POST /api/config/check-profile, by the profile's id:
//     image-maker     a plan on one zone; a production profile with a copy loaded
//     big-chat        a plan on three zones that unloads another model first
//     broken-script   an error in the script, with its line
//     library-error   an error in a library's file
//     needs-tool      no stored answer of an engine's tool
//     old-pin         a pinned build the store does not hold
//     shared-edit     a good plan; its save meets a newer revision (409)
//     any other id    a plan on one zone (a new profile, a copy)
//   saveAnswer(m, id, b, dry)  POST and PUT of a script profile
//   auditDoc(q, now)  GET /api/audit: image-maker's saves, and the change
//                     shared-edit's save meets
// scripts/ui-fixture/fx-script-editor.js drives the page to each state.

const script = (note, program) => `load("@images//sizes.star", "need_for")

# ${note}
def plan(req, fleet):
    e = engine("images")
    model = files.path("painter/painter-8b.safetensors")
    need = need_for(model.size_mib, req.options["steps"])

    nodes = fleet.nodes(can_run = e, fits = need)
    if not nodes:
        fleet.wait("no zone has room for %d MiB" % need.device_mib)

    serve = role(
        nodes[0], e,
        program = "${program}",
        args = ["--model", model, "--listen-ip", BIND, "--listen-port", PORT, "--steps", req.options["steps"], "--size", req.options["size"], "--sampler", "euler"],
        env = {"API_KEY_FILE": KEYFILE},
        needs = need,
    )
    return plan([serve], api = "images", health = "/health", ready_timeout_s = 300)
`;
const NOW = script('One image at a time, on the zone with the most room.', 'image-server');
const OLD = script('One image at a time.', 'image-server-old');
const SHORT = `def plan(req, fleet):
    e = engine("chat")
    model = files.path("chat/chat-7b.bin")
    size = req.options["context"]
    if int(size) > 32768:
        fail("context %s is more than the model was trained for" % size)
    nodes = fleet.nodes(can_run = e)
    serve = role(nodes[0], e, program = "chat-server", args = ["--model", model, "--port", PORT],
        needs = mem(device_mib = 9000, ram_mib = 1024))
    return plan([serve], api = "chat")
`;

const SPECS = {
  'image-maker': { script: NOW, options: { steps: 30, size: '1024', preview: true }, engines: { images: '2026.3' }, stage: 'production', description: 'Pictures from a text, one at a time.', aliases: ['pictures'], ttl: '15m0s' },
  'big-chat': { script: SHORT, options: { context: 32768 }, engines: { chat: 'b210' }, stage: 'test' },
  'broken-script': { script: SHORT, options: { context: 65536 }, stage: 'test' },
  'library-error': { script: NOW, options: { steps: 'many', size: '1024' }, stage: 'test' },
  'needs-tool': { script: SHORT, options: { context: 8192 }, stage: 'test' },
  'old-pin': { script: SHORT, options: { context: 8192 }, engines: { chat: 'b150', voices: '1.0' }, stage: 'test' },
  'shared-edit': { script: SHORT, options: { context: 8192 }, stage: 'test' },
};
export const isScriptProfile = id => Object.hasOwn(SPECS, id);
export const scriptSpecs = () => Object.fromEntries(Object.entries(SPECS).map(([id, s]) => [id, Object.assign({ kind: 'script' }, s)]));

export const scriptEntries = () => Object.entries(SPECS).map(([id, s]) => ({ id, kind: 'script', model: '', ctx: 0, parallel: 1, aliases: s.aliases || [], force_nodes: [], tensor_split: [], generated: false,
  needs_mib: 0, needs_basis: '', needs_measured: false, description: s.description, stage: s.stage, stage_set: true, host: 'node',
  plan: { action: id === 'image-maker' ? 'serve' : 'start', nodes: [], would_start: true } }));

const build = (name, active, tags) => ({ build: name, runtime: 'program', active, platforms: ['linux-x86_64-cuda'], digest: 'sha256:' + '0'.repeat(64), platform_digests: {}, tags });
export const enginesDoc = () => ({ engines: [
  { engine: 'chat', active: 'b214', builds: [build('b210', false, ['tested']), build('b214', true, ['tested', 'fast'])] },
  { engine: 'images', active: '2026.4', builds: [build('2026.3', false, []), build('2026.4', true, ['tested'])] },
] });

const role = (name, zone, engine, b, program, device, ram, free, serves = true) => ({ name, node: zone, node_name: zone, engine, build: b, runtime: 'program', program, args: [], device_mib: device, ram_mib: ram,
  serves, files: [], ready_timeout_s: 300, free_device_mib: free, free_ram_mib: 11800, fits: true });
const plan = (id, action, roles, o = {}) => ({ model: id, action, instance: '', placement: [], victims: [], reason: '', warning: '', ...o,
  script: { api: 'chat', keep: '', health: '/health', ready_timeout_s: 300, files: [], roles, run_ms: 4, ...(o.script || {}) } });
const failed = (id, kind, message, pos) => plan(id, 'reject', [], { reason: `profile ${id}: script: ${pos}: ${message}`, script: { run_ms: 2, error: { kind, message, pos } } });

const NEEDS_TOOL = 'needs a tool run: the check of an unsaved profile runs no engine tools and has no stored answer for this one. To get the answer, save the profile at stage test and run the saved check, or run the figures step';

export function checkAnswer(b, revision) {
  const id = b && b.id, p = (b && b.profile) || {};
  if (!id || !p.kind) return { status: 400, body: { error: { message: 'the body must be {"id": "...", "profile": {...}}', type: 'invalid_request_error' } } };
  const one = () => plan(id, 'start', [role('serve', 'zone-3', 'chat', 'b214', 'chat-server', 9000, 1024, 9500)]);
  const plans = {
    'image-maker': () => plan(id, 'start', [role('serve', 'zone-5', 'images', (p.engines || {}).images || '2026.4', 'image-server', 11200, 2048, 13300)], { instance: 'ready', script: { engines: p.engines } }),
    'big-chat': () => plan(id, 'evict', [role('w1', 'zone-3', 'chat', 'b210', 'chat-worker', 9100, 512, 9300, false), role('w2', 'zone-4', 'chat', 'b210', 'chat-worker', 9100, 512, 9700, false),
      role('serve', 'zone-5', 'chat', 'b210', 'chat-server', 11800, 1536, 13300)], { victims: [{ profile: 'gemma-4-12b', busy: false }], script: { engines: p.engines } }),
    'broken-script': () => failed(id, 'fail', 'context 65536 is more than the model was trained for', 'profile.star:6:13'),
    'library-error': () => failed(id, 'runtime', 'need_for: steps must be a number, got "many"', '@images//sizes.star:12:9'),
    'needs-tool': () => failed(id, 'runtime', 'probe chat-facts: ' + NEEDS_TOOL, 'profile.star:3:18'),
    'old-pin': () => failed(id, 'invalid', 'no build "b150" of engine "chat"', 'profile.star:2:15'),
  };
  return { status: 200, body: { id, revision, messages: [], plan: (Object.hasOwn(plans, id) ? plans[id] : one)() } };
}

export function saveAnswer(method, id, b, dry, revision) {
  const now = (b && b.profile) || {};
  // one row for each option, as the server answers
  const flat = p => Object.assign({}, p, { options: undefined }, ...Object.entries((p && p.options) || {}).map(([k, v]) => ({ ['options.' + k]: v })));
  const old = flat(SPECS[id]), next = flat(now);
  if (id === 'shared-edit') return { status: 409, body: { error: { type: 'stale_revision', message: `the configuration is at revision ${revision + 1}, not ${revision}`, current_revision: revision + 1 } } };
  const keys = [...new Set([...Object.keys(old), ...Object.keys(next)])].filter(k => k !== 'kind');
  const diff = method === 'POST' ? [{ path: 'profiles.' + id, old: null, new: now }]
    : keys.filter(k => JSON.stringify(old[k]) !== JSON.stringify(next[k])).map(k => ({ path: `profiles.${id}.${k}`, old: old[k] ?? null, new: next[k] ?? null }));
  return { status: 200, body: { revision: dry || !diff.length ? revision : revision + 1, changed: diff.length > 0, dry_run: !!dry, diff, warnings: [], restart_required: [], audit_entry_ids: [] } };
}

export function auditDoc(q, now, revision) {
  const H = 3600000, spec = (s, x) => Object.assign({ kind: 'script' }, SPECS['image-maker'], { script: s }, x);
  const e = (id, rev, h, actor, source, comment, target, before, after, diff) => ({ id, ts: now - h * H, revision: rev, actor, source, action: before ? 'update' : 'create', section: 'profiles', target, comment, before, after, diff: diff || [] });
  const all = [
    e(91, revision + 1, 0.05, 'agent:profile-tuner', 'mcp', 'room for a longer context', 'shared-edit', SPECS['shared-edit'], SPECS['shared-edit'], [{ path: 'profiles.shared-edit.options.context', old: 8192, new: 16384 }]),
    e(80, 405, 30, 'agent:profile-tuner', 'mcp', 'the server program was renamed', 'image-maker', spec(OLD), spec(NOW), [{ path: 'profiles.image-maker.options.steps', old: 20, new: 30 }, { path: 'profiles.image-maker.script', old: OLD, new: NOW }]),
    e(77, 398, 52, 'ops', 'ui', 'unload it sooner', 'image-maker', spec(OLD, { ttl: '30m0s' }), spec(OLD)),
    e(70, 380, 300, 'ops', 'ui', 'first version', 'image-maker', null, spec(OLD, { ttl: '30m0s' })),
  ];
  const es = all.filter(x => (!q.get('target') || x.target === q.get('target')) && (!q.get('section') || x.section === q.get('section')));
  return { entries: es, total_matching: es.length };
}

// scriptInstance(st) -> the status with a loaded copy of image-maker beside its instances
export function scriptInstance(st) {
  const first = (st.instances || [])[0] || {};
  return Object.assign({}, st, { instances: (st.instances || []).concat(Object.assign({}, first, { profile: 'image-maker', state: 'ready', in_flight: 0 })) });
}
