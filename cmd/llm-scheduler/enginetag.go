package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// engine show and engine tag: one build through GET and PATCH
// /api/engines/{engine}/{build}.

// shortDigest is the first 12 hex digits of a digest, as git shows commits.
func shortDigest(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

// buildRef reads "<engine>/<build>" or "<engine> <build>" from pos.
func buildRef(pos []string) (engine, build string, ok bool) {
	switch len(pos) {
	case 1:
		engine, build, ok = strings.Cut(pos[0], "/")
		return engine, build, ok && engine != "" && build != "" && !strings.Contains(build, "/")
	case 2:
		return pos[0], pos[1], pos[0] != "" && pos[1] != ""
	}
	return "", "", false
}

func buildPath(engine, build string) string {
	return "/api/engines/" + url.PathEscape(engine) + "/" + url.PathEscape(build)
}

// buildDetail is the answer of GET /api/engines/{engine}/{build}.
type buildDetail struct {
	Engine, Build, Runtime, Image, Digest, Note string
	Active                                      bool
	Platforms, Tools                            []struct {
		Platform, Digest string
		Files            []enginestore.File
	}
	Lib []struct {
		Path, SHA256 string
		Size         int
	}
	Tags     []string
	PinnedBy []string `json:"pinned_by"`
}

func engineShowCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var af apiFlags
	af.bind(fs)
	asJSON := fs.Bool("json", false, "print GET /api/engines/{engine}/{build} as it is")
	pos, err := parseAll(fs, args)
	if err != nil {
		return flagExit(err)
	}
	engine, build, ok := buildRef(pos)
	if !ok {
		fmt.Fprintln(stderr, "usage: llm-scheduler engine show <engine>/<build> [--json] [--url URL] [--key KEY]")
		return 2
	}
	code, b, err := af.call("GET", buildPath(engine, build), nil, -1, "", 60*time.Second)
	if err != nil || code != 200 {
		return apiFail(stderr, "engine show", code, b, err)
	}
	if *asJSON {
		var out bytes.Buffer
		json.Indent(&out, b, "", "  ")
		fmt.Fprintln(stdout, out.String())
		return 0
	}
	var d buildDetail
	if err := json.Unmarshal(b, &d); err != nil {
		fmt.Fprintln(stderr, "engine show:", err)
		return 1
	}
	active := "not active"
	if d.Active {
		active = "active"
	}
	fmt.Fprintf(stdout, "%s/%s (%s, runtime %s)\n", d.Engine, d.Build, active, d.Runtime)
	fmt.Fprintf(stdout, "digest     %s\n", d.Digest)
	if d.Image != "" {
		fmt.Fprintf(stdout, "image      %s\n", d.Image)
	}
	fmt.Fprintf(stdout, "tags       %s\n", listOrNone(d.Tags))
	if d.Note != "" {
		fmt.Fprintf(stdout, "note       %s\n", d.Note)
	}
	fmt.Fprintf(stdout, "pinned by  %s\n", listOrNone(d.PinnedBy))
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	for _, group := range []struct {
		kind string
		list []struct {
			Platform, Digest string
			Files            []enginestore.File
		}
	}{{"platform", d.Platforms}, {"tools", d.Tools}} {
		for _, p := range group.list {
			fmt.Fprintf(tw, "%s %s\tdigest %s\n", group.kind, p.Platform, p.Digest)
			for _, f := range p.Files {
				fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\n", f.Mode, f.Size, f.SHA256, f.Path)
			}
		}
	}
	for _, l := range d.Lib {
		fmt.Fprintf(tw, "lib\t%d\t%s\t%s\n", l.Size, l.SHA256, l.Path)
	}
	tw.Flush()
	return 0
}

// tagArgs splits engine tag's arguments into flags, positional arguments
// and tag changes: +TAG adds, -TAG removes. A -NAME that is one of the
// command's flags is the flag; after --, every +TAG and -TAG is a change.
func tagArgs(args []string) (flags, pos, add, remove []string) {
	valued := map[string]bool{"url": true, "key": true, "note": true, "comment": true}
	plain := map[string]bool{"clear-note": true, "h": true, "help": true}
	changes := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--" && !changes:
			changes = true
		case strings.HasPrefix(a, "+"):
			add = append(add, a[1:])
		case changes && strings.HasPrefix(a, "-"):
			remove = append(remove, a[1:])
		case strings.HasPrefix(a, "-"):
			name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
			switch {
			case valued[name]:
				flags = append(flags, a)
				if !hasValue && i+1 < len(args) {
					i++
					flags = append(flags, args[i])
				}
			case plain[name], strings.HasPrefix(a, "--"):
				flags = append(flags, a) // an unknown --flag is the flag parser's error
			default:
				remove = append(remove, a[1:])
			}
		default:
			pos = append(pos, a)
		}
	}
	return flags, pos, add, remove
}

func engineTagCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine tag", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var af apiFlags
	af.bind(fs)
	note := fs.String("note", "", "set the build's note (one line, at most 200 bytes; --note \"\" clears it)")
	clearNote := fs.Bool("clear-note", false, "remove the build's note")
	comment := fs.String("comment", "", "comment for the audit log")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: llm-scheduler engine tag <engine>/<build> [+TAG]... [-TAG]... [--note TEXT | --clear-note] [--comment TEXT] [--url URL] [--key KEY]")
		fmt.Fprintln(stderr, "+TAG adds a tag, -TAG removes one (after --, also a tag named like a flag). With no change, prints the build's tags.")
		fmt.Fprintln(stderr, "Tags are labels for people: a profile's engines pin names a build, never a tag.")
		fs.PrintDefaults()
	}
	flags, pos, add, remove := tagArgs(args)
	if err := fs.Parse(flags); err != nil {
		return flagExit(err)
	}
	pos = append(pos, fs.Args()...)
	noteGiven := false // --note "" is given too: it clears the note
	fs.Visit(func(f *flag.Flag) { noteGiven = noteGiven || f.Name == "note" })
	engine, build, ok := buildRef(pos)
	if !ok || (*clearNote && noteGiven) {
		fs.Usage()
		return 2
	}
	noteSet := *clearNote || noteGiven
	if len(add)+len(remove) == 0 && !noteSet {
		code, b, err := af.call("GET", buildPath(engine, build), nil, -1, "", 60*time.Second)
		if err != nil || code != 200 {
			return apiFail(stderr, "engine tag", code, b, err)
		}
		var d buildDetail
		json.Unmarshal(b, &d)
		printLabels(stdout, d.Engine, d.Build, d.Tags, d.Note)
		return 0
	}
	body := map[string]any{"comment": *comment}
	if len(add) > 0 {
		body["add"] = add
	}
	if len(remove) > 0 {
		body["remove"] = remove
	}
	if noteSet {
		body["note"] = *note // --clear-note: ""
	}
	bb, _ := json.Marshal(body)
	code, b, err := af.call("PATCH", buildPath(engine, build), bytes.NewReader(bb), int64(len(bb)), "application/json", 60*time.Second)
	if err != nil || code != 200 {
		return apiFail(stderr, "engine tag", code, b, err)
	}
	var r struct {
		Engine, Build, Note string
		Tags                []string
	}
	json.Unmarshal(b, &r)
	printLabels(stdout, r.Engine, r.Build, r.Tags, r.Note)
	return 0
}

func printLabels(w io.Writer, engine, build string, tags []string, note string) {
	fmt.Fprintf(w, "%s/%s: tags %s\n", engine, build, listOrNone(tags))
	if note != "" {
		fmt.Fprintf(w, "note: %s\n", note)
	}
}
