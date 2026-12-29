package script

import (
	"context"
	"testing"
)

// An engine value's digest(platform) is what a role of it runs on that
// platform (Engine.DigestFor), the digest its measurement rows are kept
// under: a platform's files, a container's image, else the build's name.
func TestEngineDigest(t *testing.T) {
	h := newHost()
	e := withDigests(h.engines["llama/b100"], map[string]string{"linux-x86_64-cuda": "c0ffee"})
	h.engines["llama/b100"], h.engines["llama/"] = e, e
	src := `
def plan(req, fleet):
    e, v = engine("llama"), engine("vllm")
    got = [hasattr(e, "digest"), e.digest("linux-x86_64-cuda"), e.digest("linux-x86_64-vulkan"), v.digest("linux-x86_64-cuda")]
    want = [True, "files:c0ffee", "build:b100", "image:sha256:abc"]
    if got != want:
        fail("digests %r, want %r" % (got, want))
    r = role("n1", e, program = "server", args = ["--port", PORT], needs = mem(device_mib = 1))
    return plan([r], api = "chat")
`
	if _, err := Run(context.Background(), src, Request{Profile: "p"}, h, Limits{}); err != nil {
		t.Fatal(err)
	}
}

func withDigests(e Engine, d map[string]string) Engine {
	e.Digests = d
	return e
}
