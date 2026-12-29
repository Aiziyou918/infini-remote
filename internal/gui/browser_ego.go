package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Only a fresh open/status with no possible page effects may switch providers.
var errEgoUnavailable = errors.New("ego-browser is unavailable on the target")

type egoBrowser struct {
	gate      chan struct{}
	pages     map[string]*egoPage
	checkHold func(context.Context) error
}

type egoPage struct {
	space  string
	url    string
	refs   map[string]string
	readAt time.Time
}

func newEgoBrowser() *egoBrowser {
	return &egoBrowser{gate: make(chan struct{}, 1), pages: make(map[string]*egoPage)}
}

func egoExecutable() string {
	name := "ego-browser"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if path, err := exec.LookPath(name); err == nil && filepath.IsAbs(path) {
		return path
	}
	// launchd and non-interactive SSH often omit the onboarding symlink.
	if runtime.GOOS == "darwin" {
		if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
			if path, err := exec.LookPath(filepath.Join(home, ".local", "bin", name)); err == nil {
				return path
			}
		}
	}
	return ""
}

func egoDenied(message string) error {
	return protocol.NewError(protocol.ErrCapabilityUnavailable, false, protocol.SideEffectNone, message,
		"Stop on takeover. Do not retry the action or switch providers.", nil)
}

func (b *egoBrowser) call(ctx context.Context, p protocol.BrowserParams) (json.RawMessage, error) {
	path := egoExecutable()
	if path == "" {
		if p.Action == "status" || p.Action == "open" {
			return nil, errEgoUnavailable
		}
		return nil, egoDenied("Ego is unavailable for this page")
	}
	if p.Action == "status" {
		return json.RawMessage(`{"provider":"ego","installed":true,"scope":"task_space"}`), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// A read or action consumes all prior refs atomically, including on failure.
	select {
	case b.gate <- struct{}{}:
		defer func() { <-b.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// Another page operation may have held the gate while the user paused.
	if b.checkHold != nil {
		if err := b.checkHold(ctx); err != nil {
			return nil, err
		}
	}
	id := p.PageID
	page := b.pages[id]
	if p.Action == "open" {
		if len(b.pages) >= 8 {
			return nil, egoDenied("close an existing Ego task page first")
		}
		id = "ego-" + uuid.NewString()
		page = new(egoPage)
	} else if page == nil {
		return nil, egoDenied("unknown or released Ego page")
	}
	args := map[string]string{"action": p.Action, "name": "Infini Remote " + id, "space": page.space}
	switch p.Action {
	case "open":
		args["url"] = p.URL
	case "click", "fill":
		ref := page.refs[p.Ref]
		if ref == "" || time.Since(page.readAt) > time.Minute {
			return nil, protocol.NewError(protocol.ErrStaleGUIRef, false, protocol.SideEffectNone,
				"unknown or stale Ego control", "Read this page again and use a fresh controls[].ref.", nil)
		}
		args["ref"], args["url"] = ref, page.url
		if p.Action == "fill" {
			args["text"] = p.Text
		}
	case "read", "close":
	default:
		return nil, egoDenied("unsupported Ego action")
	}
	page.refs = nil
	reply, err := runEgo(ctx, path, args)
	if err != nil {
		return nil, err
	}
	if reply.Blocked {
		delete(b.pages, id)
		return nil, egoDenied("Ego task was released, taken over or is no longer available")
	}
	if reply.Stale {
		return nil, protocol.NewError(protocol.ErrStaleGUIRef, false, protocol.SideEffectNone, "Ego page changed", "Read the page again before acting.", nil)
	}
	if !reply.OK {
		return nil, egoUnknown()
	}
	out := map[string]any{"provider": "ego", "page_id": id}
	switch p.Action {
	case "open":
		if reply.Space == "" {
			return nil, egoUnknown()
		}
		page.space = reply.Space
		b.pages[id] = page
	case "read":
		if reply.URL == "" {
			return nil, egoUnknown()
		}
		page.url, page.readAt = reply.URL, time.Now()
		out["snapshot"], out["controls"] = reply.Snapshot, page.controls(reply.Snapshot)
		if reply.Truncated {
			out["truncated"] = true
		}
	case "click", "fill":
		out["dispatched"] = true
	case "close":
		delete(b.pages, id)
		out["closed"] = true
	}
	return json.Marshal(out)
}

// Never pass caller-provided selectors to Ego. Ref numbers can repeat in
// successive snapshots and in other task spaces, so issue fresh opaque IDs.
var egoRef = regexp.MustCompile(`(?m)^[ \t]*(?:[-*][ \t]+)?(@[0-9]{1,12})\b(?:[ \t]+([^\r\n]{1,180}))?`)

func (p *egoPage) controls(snapshot string) []map[string]string {
	p.refs = make(map[string]string)
	controls := make([]map[string]string, 0)
	for _, match := range egoRef.FindAllStringSubmatch(snapshot, 120) {
		ref := uuid.NewString()
		p.refs[ref] = match[1]
		controls = append(controls, map[string]string{"ref": ref, "target": match[1], "name": match[2]})
	}
	return controls
}

type egoResult struct {
	OK        bool   `json:"ok"`
	Space     string `json:"space"`
	URL       string `json:"url"`
	Snapshot  string `json:"snapshot"`
	Truncated bool   `json:"truncated"`
	Blocked   bool   `json:"blocked"`
	Stale     bool   `json:"stale"`
}

func egoUnknown() error {
	return protocol.NewError(protocol.ErrOutcomeUnknown, false, protocol.SideEffectUnknown,
		"Ego did not confirm the requested action", "Check the task in Ego. Do not repeat the action or switch providers.", nil)
}

func runEgo(ctx context.Context, path string, args map[string]string) (egoResult, error) {
	var reply egoResult
	payload, err := json.Marshal(args)
	if err != nil {
		return reply, err
	}
	// The CLI also prints task summaries and plugin hints. Accept only this
	// invocation's framed JSON and never forward stderr, URLs or the script.
	prefix := "IR_EGO_" + uuid.NewString() + ":"
	cmd := exec.CommandContext(ctx, path, "nodejs")
	cmd.WaitDelay = time.Second
	cmd.Stdin = strings.NewReader("const prefix = \"" + prefix + "\";\nconst input = " + string(payload) + ";\n" + egoScript)
	data, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if args["action"] == "open" && ctx.Err() == nil && len(data) == 0 &&
			(errors.Is(err, os.ErrNotExist) || (errors.As(err, &exit) && strings.TrimSpace(string(exit.Stderr)) == "Failed to start ego lite")) {
			return reply, errEgoUnavailable
		}
		return reply, egoUnknown()
	}
	for line := range bytes.Lines(data) {
		if framed, ok := bytes.CutPrefix(line, []byte(prefix)); ok && json.Unmarshal(framed, &reply) == nil {
			return reply, nil
		}
	}
	return reply, egoUnknown()
}

// All operations target p1 in a space created by this manager. No listing,
// claiming, handoff reversal, arbitrary script or user-tab operations.
const egoScript = `
async function run() {
  if (input.action === "open") {
    const task = await createTaskSpace(input.name);
    await task.page("p1").goto(input.url);
    return {ok: true, space: String(task.spaceId)};
  }
  let task;
  try { task = await useTaskSpace(input.name); }
  catch { return {blocked: true}; }
  if (String(task.spaceId) !== input.space || task.ownership === "user" ||
      task.ownership === "agentDelegatedToUser") return {blocked: true};
  if (input.action === "close") {
    await task.finish({keep: []});
    return {ok: true};
  }
  const page = task.page("p1");
  if (page.openedBy === "unknown") return {blocked: true};
  const url = await page.url();
  const u = new URL(url);
  if (!["https:", "http:"].includes(u.protocol) || u.username || u.password) return {blocked: true};
  if (input.action === "read") {
    const text = await page.snapshot({scope: "full_page"});
    if (url !== await page.url()) return {stale: true};
    return {ok: true, url, snapshot: text.slice(0, 48000), truncated: text.length > 48000};
  }
  if (url !== input.url) return {stale: true};
  if (input.action === "click") await page.click(input.ref);
  else if (input.action === "fill") await page.fill(input.ref, input.text);
  else return {blocked: true};
  return {ok: true};
}
console.log(prefix + JSON.stringify(await run()));
`
