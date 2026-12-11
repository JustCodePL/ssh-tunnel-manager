package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"ssh-tunnel-manager/internal/prefs"
)

// An irreversible action an agent asks for waits for the user in a window of
// its own, above other windows: Allow, Allow for this session (until the app
// quits) or Deny. Without an answer in consentTimeout the call fails.

const (
	consentTimeout      = 2 * time.Minute
	eventConsentChanged = "consent:changed"
	consentWindowPrefix = "consent-"
)

// Answers to a consent window.
const (
	ConsentAllow   = "allow"
	ConsentSession = "session"
	ConsentDeny    = "deny"
)

// ConsentRequest is what the consent window shows.
type ConsentRequest struct {
	ID     string `json:"id"`
	Client string `json:"client"`
	Tool   string `json:"tool"`
	Target string `json:"target"`
	// Action says in a few words what the agent wants to do.
	Action string `json:"action"`
	// Detail is the whole command or path.
	Detail    string    `json:"detail"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type pendingConsent struct {
	request ConsentRequest
	answer  chan string
}

type consentQueue struct {
	mu      sync.Mutex
	nextID  int
	pending map[string]*pendingConsent
	closed  bool
}

// mcpAllowance is what the user allowed "for this session": one client, one
// tool, one target, and within it one scope (a local file) or all of it.
type mcpAllowance struct{ client, tool, target, scope string }

// askConsent asks the user before an irreversible action, unless the tool's
// Ask first is off, the target's level is Bypass, or the user allowed this
// tool on this target for the session. It returns nil when allowed.
func (call *mcpCall) askConsent(target, action, detail string, scope ...string) error {
	return call.askConsentBypass(call.app.effectiveMCPLevel(target) == prefs.MCPBypass, target, action, detail, scope...)
}

// askConsentBypass is askConsent for an action whose caller decides whether
// Bypass applies, because it touches several targets.
func (call *mcpCall) askConsentBypass(bypass bool, target, action, detail string, scope ...string) error {
	a := call.app
	if bypass || !a.mcpAskFirst(call.tool) {
		return nil
	}
	// The allowance is this client's, for this tool on this target, and
	// within the scope given (one local file).
	key := mcpAllowance{client: call.session.Client.Name, tool: call.tool.Name, target: target, scope: strings.Join(scope, "|")}
	a.mcp.mu.Lock()
	allowed := a.mcp.allowed[key]
	a.mcp.mu.Unlock()
	if allowed {
		call.consent = mcpResultAllowed + " (for this session)"
		return nil
	}
	answer, err := a.waitForConsent(call.ctx, call.session.InputDone(), ConsentRequest{
		Client: call.session.Client.Name,
		Tool:   call.tool.Name,
		Target: displayTarget(target),
		Action: action,
		Detail: detail,
	})
	if err != nil {
		return err
	}
	switch answer {
	case ConsentSession:
		a.mcp.mu.Lock()
		a.mcp.allowed[key] = true
		a.mcp.mu.Unlock()
		call.consent = mcpResultAllowed + " (for this session)"
		return nil
	case ConsentAllow:
		call.consent = mcpResultAllowed
		return nil
	}
	return &mcpDenied{"The user denied this action."}
}

// waitForConsent shows the request and waits for the user's answer.
func (a *App) waitForConsent(ctx context.Context, inputDone <-chan struct{}, req ConsentRequest) (string, error) {
	pending := &pendingConsent{answer: make(chan string, 1)}
	a.consent.mu.Lock()
	if a.consent.closed {
		a.consent.mu.Unlock()
		return "", fmt.Errorf("the app is quitting")
	}
	a.consent.nextID++
	req.ID = fmt.Sprintf("%d", a.consent.nextID)
	req.ExpiresAt = time.Now().Add(consentTimeout)
	pending.request = req
	a.consent.pending[req.ID] = pending
	a.consent.mu.Unlock()

	window := a.openConsentWindow(req)
	a.emit(eventConsentChanged)
	defer func() {
		a.consent.mu.Lock()
		delete(a.consent.pending, req.ID)
		a.consent.mu.Unlock()
		if window != nil {
			window.Close()
		}
		a.emit(eventConsentChanged)
	}()

	timer := time.NewTimer(consentTimeout)
	defer timer.Stop()
	select {
	case answer := <-pending.answer:
		return answer, nil
	case <-timer.C:
		return "", &mcpDenied{fmt.Sprintf("Waiting for the user's consent: nobody answered within %s, so nothing was done.", consentTimeout)}
	case <-ctx.Done():
		return "", ctx.Err()
	case <-inputDone:
		// The client ended the session: a killed client looks the same as
		// one that only closed its input, and nobody may wait for the answer.
		return "", &mcpDenied{"The session ended before the user answered, so nothing was done."}
	}
}

func (a *App) openConsentWindow(req ConsentRequest) *application.WebviewWindow {
	if a.wails == nil || isServerBuild {
		return nil
	}
	// An app started hidden must be unhidden before a window of it can show.
	if a.takeAppHidden() {
		application.InvokeSync(a.wails.Show)
	}
	name := consentWindowPrefix + req.ID
	w := a.wails.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             name,
		Title:            "Allow an agent's action?",
		Width:            520,
		Height:           340,
		MinWidth:         420,
		MinHeight:        280,
		AlwaysOnTop:      true,
		InitialPosition:  application.WindowCentered,
		BackgroundColour: windowBackground(runtime.GOOS, a.prefs.Get().Theme),
		URL:              "/?consent=" + url.QueryEscape(req.ID),
		Mac:              macWindowStyle(),
		Windows:          application.WindowsWindow{Theme: application.Dark},
	})
	// Closing the window without an answer denies.
	w.RegisterHook(events.Common.WindowClosing, func(*application.WindowEvent) {
		a.answerConsent(req.ID, ConsentDeny)
	})
	w.Show()
	w.Focus()
	return w
}

// GetConsentRequest returns a waiting request, for its window. The ID "next"
// returns the oldest one, for a build without native windows.
func (a *App) GetConsentRequest(id string) (*ConsentRequest, error) {
	a.consent.mu.Lock()
	defer a.consent.mu.Unlock()
	if id == "next" {
		var oldest *pendingConsent
		for _, p := range a.consent.pending {
			if oldest == nil || p.request.ExpiresAt.Before(oldest.request.ExpiresAt) {
				oldest = p
			}
		}
		if oldest == nil {
			return nil, nil
		}
		req := oldest.request
		return &req, nil
	}
	p, ok := a.consent.pending[id]
	if !ok {
		return nil, fmt.Errorf("this request is no longer waiting")
	}
	req := p.request
	return &req, nil
}

// GetConsentRequests lists the waiting requests, oldest first.
func (a *App) GetConsentRequests() []ConsentRequest {
	a.consent.mu.Lock()
	defer a.consent.mu.Unlock()
	out := make([]ConsentRequest, 0, len(a.consent.pending))
	for _, p := range a.consent.pending {
		out = append(out, p.request)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExpiresAt.Before(out[j].ExpiresAt) })
	return out
}

// AnswerConsent records the user's answer: allow, session or deny.
func (a *App) AnswerConsent(id, answer string) error {
	switch answer {
	case ConsentAllow, ConsentSession, ConsentDeny:
	default:
		return fmt.Errorf("unknown answer %q", answer)
	}
	if !a.answerConsent(id, answer) {
		return fmt.Errorf("this request is no longer waiting")
	}
	return nil
}

func (a *App) answerConsent(id, answer string) bool {
	a.consent.mu.Lock()
	p, ok := a.consent.pending[id]
	a.consent.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case p.answer <- answer:
	default:
	}
	return true
}

// closeConsents denies every waiting request when the app quits.
func (a *App) closeConsents() {
	a.consent.mu.Lock()
	a.consent.closed = true
	var pending []*pendingConsent
	for _, p := range a.consent.pending {
		pending = append(pending, p)
	}
	a.consent.mu.Unlock()
	for _, p := range pending {
		select {
		case p.answer <- ConsentDeny:
		default:
		}
	}
	slog.Debug("mcp: consent requests closed", "count", len(pending))
}
