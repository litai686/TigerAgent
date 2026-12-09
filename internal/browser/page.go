package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

const (
	defaultActionTimeout = 30 * time.Second
	defaultNavTimeout    = 30 * time.Second
	maxSnapshotItems     = 200
	// elementLookupTimeout bounds ref/selector resolution. rod retries
	// Element until the page deadline, so without a bound a stale ref or a
	// typo'd selector burns the whole action timeout and then reports a
	// misleading "browser action timed out".
	elementLookupTimeout = 3 * time.Second
)

// ConsoleEntry is one captured console message or uncaught exception.
type ConsoleEntry struct {
	Level string    `json:"level"`
	Text  string    `json:"text"`
	URL   string    `json:"url,omitempty"`
	Line  int       `json:"line,omitempty"`
	Time  time.Time `json:"time"`
}

// NetworkEntry is one captured request/response pair.
type NetworkEntry struct {
	ID         string `json:"id"`
	Method     string `json:"method,omitempty"`
	URL        string `json:"url"`
	Type       string `json:"type,omitempty"`
	Status     int    `json:"status,omitempty"`
	MimeType   string `json:"mime_type,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Error      string `json:"error,omitempty"`
	started    time.Time
}

// SnapshotEntry is one interactive element returned by action=snapshot.
type SnapshotEntry struct {
	Ref   int    `json:"ref"`
	Role  string `json:"role"`
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
	Href  string `json:"href,omitempty"`
}

// Page wraps the single rod page and owns the bounded event buffers.
type Page struct {
	rod        *rod.Page
	shotsDir   string
	maxConsole int
	maxNetwork int

	mu      sync.Mutex
	console []ConsoleEntry
	network []NetworkEntry
}

func newPage(page *rod.Page, shotsDir string, maxConsole, maxNetwork int) *Page {
	p := &Page{
		rod:        page,
		shotsDir:   shotsDir,
		maxConsole: maxConsole,
		maxNetwork: maxNetwork,
	}
	wait := page.EachEvent(
		func(e *proto.RuntimeConsoleAPICalled) { p.addConsole(e) },
		func(e *proto.RuntimeExceptionThrown) { p.addException(e) },
		func(e *proto.NetworkRequestWillBeSent) { p.addRequest(e) },
		func(e *proto.NetworkResponseReceived) { p.addResponse(e) },
		func(e *proto.NetworkLoadingFailed) { p.addFailure(e) },
	)
	go wait()
	return p
}

// Close stops the page and its event listener.
func (p *Page) Close() error {
	if p.rod == nil {
		return nil
	}
	return p.rod.Close()
}

// TargetID identifies the page in the browser.
func (p *Page) TargetID() string {
	if p.rod == nil {
		return ""
	}
	return string(p.rod.TargetID)
}

// Info returns the current URL and title.
func (p *Page) Info(ctx context.Context) (string, string) {
	info, err := p.target(ctx, 0).Info()
	if err != nil {
		return "", ""
	}
	return info.URL, info.Title
}

type actionTimeoutKey struct{}

// WithActionTimeout sets a per-action override for page operations.
// The browser tool uses it to make timeout_ms effective for every action.
func WithActionTimeout(ctx context.Context, timeout time.Duration) context.Context {
	if timeout <= 0 {
		return ctx
	}
	return context.WithValue(ctx, actionTimeoutKey{}, timeout)
}

func actionTimeout(ctx context.Context, fallback time.Duration) time.Duration {
	if fallback <= 0 {
		fallback = defaultActionTimeout
	}
	if override, ok := ctx.Value(actionTimeoutKey{}).(time.Duration); ok && override > 0 {
		return override
	}
	return fallback
}

func (p *Page) target(ctx context.Context, timeout time.Duration) *rod.Page {
	return p.rod.Context(ctx).Timeout(actionTimeout(ctx, timeout))
}

// Navigate navigates the page and waits for the requested lifecycle state.
func (p *Page) Navigate(ctx context.Context, url, waitUntil string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = defaultNavTimeout
	}
	target := p.target(ctx, timeout)
	switch waitUntil {
	case "domcontentloaded":
		wait := target.WaitEvent(&proto.PageDomContentEventFired{})
		if err := target.Navigate(url); err != nil {
			return navError(err)
		}
		wait()
	case "networkidle":
		if err := target.Navigate(url); err != nil {
			return navError(err)
		}
		target.WaitRequestIdle(500*time.Millisecond, nil, nil, nil)()
	default:
		if err := target.Navigate(url); err != nil {
			return navError(err)
		}
		if err := target.WaitLoad(); err != nil {
			return navError(err)
		}
	}
	return nil
}

// Snapshot returns visible interactive elements with stable refs.
func (p *Page) Snapshot(ctx context.Context, selector string, limit int) ([]SnapshotEntry, error) {
	if limit <= 0 || limit > maxSnapshotItems {
		limit = maxSnapshotItems
	}
	target := p.target(ctx, 0)
	res, err := target.Eval(snapshotJS, selector, limit)
	if err != nil {
		return nil, normalizeError(err)
	}
	value := res.Value.Val()
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var entries []SnapshotEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("decode snapshot: %w", err)
	}
	return entries, nil
}

// Click clicks the element identified by ref or selector. It uses a direct
// mouse click at the element's center instead of rod's Element.Click: the
// latter waits for actionability and can block until the action deadline on
// pages with overlays or transient layout changes.
func (p *Page) Click(ctx context.Context, ref int, selector string) error {
	el, err := p.element(ctx, ref, selector)
	if err != nil {
		return err
	}
	if err := el.ScrollIntoView(); err != nil {
		return normalizeError(err)
	}
	shape, err := el.Shape()
	if err != nil {
		return normalizeError(err)
	}
	box := shape.Box()
	if box == nil || box.Width <= 0 || box.Height <= 0 {
		return newError(ErrInvalidAction, "element has no clickable box", "call action=snapshot again")
	}
	target := p.target(ctx, 0)
	point := proto.NewPoint(box.X+box.Width/2, box.Y+box.Height/2)
	if err := target.Mouse.MoveTo(point); err != nil {
		return normalizeError(err)
	}
	return normalizeError(target.Mouse.Click(proto.InputMouseButtonLeft, 1))
}

// Type focuses an element, selects existing text, and inputs text.
func (p *Page) Type(ctx context.Context, ref int, selector, text string) error {
	el, err := p.element(ctx, ref, selector)
	if err != nil {
		return err
	}
	if err := el.SelectAllText(); err != nil {
		return normalizeError(err)
	}
	if text == "" {
		return normalizeError(p.target(ctx, 0).Keyboard.Press(input.Backspace))
	}
	return normalizeError(el.Input(text))
}

// Press sends a key or key combination, optionally focusing an element first.
func (p *Page) Press(ctx context.Context, ref int, selector, key string) error {
	target := p.target(ctx, 0)
	if ref > 0 || selector != "" {
		el, err := p.element(ctx, ref, selector)
		if err != nil {
			return err
		}
		if err := el.Focus(); err != nil {
			return normalizeError(err)
		}
	}
	modifiers, final, err := parseKey(key)
	if err != nil {
		return err
	}
	actions := target.KeyActions()
	if len(modifiers) > 0 {
		actions.Press(modifiers...)
	}
	actions.Type(final)
	return normalizeError(actions.Do())
}

// Scroll scrolls an element into view or moves the page.
func (p *Page) Scroll(ctx context.Context, ref int, selector, direction string) error {
	if ref > 0 || selector != "" {
		el, err := p.element(ctx, ref, selector)
		if err != nil {
			return err
		}
		return normalizeError(el.ScrollIntoView())
	}
	var delta float64
	switch strings.ToLower(direction) {
	case "up":
		delta = -600
	case "top":
		delta = -100000
	case "bottom":
		delta = 100000
	default:
		delta = 600
	}
	return normalizeError(p.target(ctx, 0).Mouse.Scroll(0, delta, 10))
}

// Wait waits for a selector or a text fragment.
func (p *Page) Wait(ctx context.Context, selector, text string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = defaultActionTimeout
	}
	deadline := time.Now().Add(timeout)
	target := p.target(ctx, timeout)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if selector != "" {
			if ok, _, _ := target.Has(selector); ok {
				return nil
			}
		} else if text != "" {
			res, err := target.Eval(`(needle) => !!(document.body && document.body.innerText.includes(needle))`, text)
			if err == nil && res.Value.Val() == true {
				return nil
			}
		} else {
			return newError(ErrInvalidAction, "wait needs selector or text", "pass selector or text")
		}
		if time.Now().After(deadline) {
			return newError(ErrTimeout, "wait timed out", "increase timeout_ms or re-snapshot")
		}
		select {
		case <-ctx.Done():
			return normalizeError(ctx.Err())
		case <-ticker.C:
		}
	}
}

// Evaluate runs a JavaScript expression in the page.
func (p *Page) Evaluate(ctx context.Context, expression string) (string, error) {
	if strings.TrimSpace(expression) == "" {
		return "", newError(ErrInvalidAction, "expression is required", "pass an expression")
	}
	res, err := p.target(ctx, 0).Eval("() => (" + expression + ")")
	if err != nil {
		return "", normalizeError(err)
	}
	value := res.Value.Val()
	if value == nil {
		return res.Description, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value), nil
	}
	return string(raw), nil
}

// Screenshot captures a PNG and writes it under the session shots directory.
func (p *Page) Screenshot(ctx context.Context, fullPage bool, ref int, selector string) (string, int64, error) {
	if err := os.MkdirAll(p.shotsDir, 0o700); err != nil {
		return "", 0, err
	}
	target := p.target(ctx, 0)
	if ref > 0 || selector != "" {
		el, err := p.element(ctx, ref, selector)
		if err != nil {
			return "", 0, err
		}
		data, err := el.Screenshot(proto.PageCaptureScreenshotFormatPng, 90)
		if err != nil {
			return "", 0, normalizeError(err)
		}
		path := filepath.Join(p.shotsDir, fmt.Sprintf("%d-element.png", time.Now().UnixNano()))
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return "", 0, err
		}
		return path, int64(len(data)), nil
	}
	data, err := target.Screenshot(fullPage, nil)
	if err != nil {
		return "", 0, normalizeError(err)
	}
	path := filepath.Join(p.shotsDir, fmt.Sprintf("%d.png", time.Now().UnixNano()))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", 0, err
	}
	return path, int64(len(data)), nil
}

// Console returns the most recent console entries.
func (p *Page) Console(limit int) []ConsoleEntry {
	if limit <= 0 || limit > p.maxConsole {
		limit = p.maxConsole
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	start := len(p.console) - limit
	if start < 0 {
		start = 0
	}
	out := make([]ConsoleEntry, len(p.console)-start)
	copy(out, p.console[start:])
	return out
}

// Network returns recent network entries. requestID selects one entry and
// returns its response body separately.
func (p *Page) Network(ctx context.Context, limit int, requestID string) ([]NetworkEntry, string, error) {
	p.mu.Lock()
	entries := make([]NetworkEntry, len(p.network))
	copy(entries, p.network)
	p.mu.Unlock()

	if requestID != "" {
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].ID != requestID {
				continue
			}
			res, err := proto.NetworkGetResponseBody{RequestID: proto.NetworkRequestID(requestID)}.
				Call(p.target(ctx, 0))
			if err != nil {
				return nil, "", normalizeError(err)
			}
			body := res.Body
			if res.Base64Encoded {
				if decoded, decodeErr := base64.StdEncoding.DecodeString(body); decodeErr == nil {
					body = string(decoded)
				}
			}
			return nil, truncate(body, 16*1024), nil
		}
		return nil, "", newError(ErrInvalidAction, "request_id not found", "call action=network without request_id")
	}

	if limit <= 0 || limit > p.maxNetwork {
		limit = p.maxNetwork
	}
	start := len(entries) - limit
	if start < 0 {
		start = 0
	}
	return entries[start:], "", nil
}

func (p *Page) element(ctx context.Context, ref int, selector string) (*rod.Element, error) {
	sel := strings.TrimSpace(selector)
	if ref > 0 {
		sel = fmt.Sprintf(`[data-adm-ref="%d"]`, ref)
	}
	if sel == "" {
		return nil, newError(ErrInvalidAction, "ref or selector is required", "pass ref from snapshot or a CSS selector")
	}
	lookupCtx, cancel := context.WithTimeout(ctx, elementLookupTimeout)
	defer cancel()
	lookup := p.rod.Context(lookupCtx)
	var el *rod.Element
	var err error
	if ref > 0 {
		// Refs are snapshot-scoped, so a single query is enough: waiting
		// would only delay the stale_ref answer the model needs.
		var ok bool
		ok, el, err = lookup.Has(sel)
		if err == nil && !ok {
			return nil, newError(ErrStaleRef, fmt.Sprintf("ref %d no longer exists", ref), "call action=snapshot again")
		}
	} else {
		el, err = lookup.Element(sel)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, NewElementNotFound(sel)
		}
	}
	if err != nil {
		return nil, normalizeError(err)
	}
	// Rebind the element to a fresh action context: the lookup deadline is
	// smaller than the action budget and must not cap the follow-up steps.
	return el.Context(p.target(ctx, 0).GetContext()), nil
}

func (p *Page) addConsole(e *proto.RuntimeConsoleAPICalled) {
	entry := ConsoleEntry{
		Level: string(e.Type),
		Text:  remoteText(e.Args),
		Time:  time.Now(),
	}
	if e.StackTrace != nil && len(e.StackTrace.CallFrames) > 0 {
		entry.URL = e.StackTrace.CallFrames[0].URL
		entry.Line = e.StackTrace.CallFrames[0].LineNumber
	}
	p.mu.Lock()
	p.console = appendBounded(p.console, entry, p.maxConsole)
	p.mu.Unlock()
}

func (p *Page) addException(e *proto.RuntimeExceptionThrown) {
	details := e.ExceptionDetails
	if details == nil {
		return
	}
	text := details.Text
	if details.Exception != nil && details.Exception.Description != "" {
		text = details.Exception.Description
	}
	entry := ConsoleEntry{
		Level: "error",
		Text:  "Uncaught " + truncate(text, 2000),
		URL:   details.URL,
		Line:  details.LineNumber,
		Time:  time.Now(),
	}
	p.mu.Lock()
	p.console = appendBounded(p.console, entry, p.maxConsole)
	p.mu.Unlock()
}

func (p *Page) addRequest(e *proto.NetworkRequestWillBeSent) {
	if e.Request == nil {
		return
	}
	entry := NetworkEntry{
		ID:      string(e.RequestID),
		Method:  e.Request.Method,
		URL:     redactURL(e.Request.URL),
		Type:    string(e.Type),
		started: time.Now(),
	}
	p.mu.Lock()
	p.network = appendBounded(p.network, entry, p.maxNetwork)
	p.mu.Unlock()
}

func (p *Page) addResponse(e *proto.NetworkResponseReceived) {
	if e.Response == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.network) - 1; i >= 0; i-- {
		if p.network[i].ID != string(e.RequestID) {
			continue
		}
		p.network[i].Status = e.Response.Status
		p.network[i].MimeType = e.Response.MIMEType
		if !p.network[i].started.IsZero() {
			p.network[i].DurationMS = time.Since(p.network[i].started).Milliseconds()
		}
		return
	}
}

func (p *Page) addFailure(e *proto.NetworkLoadingFailed) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.network) - 1; i >= 0; i-- {
		if p.network[i].ID != string(e.RequestID) {
			continue
		}
		p.network[i].Error = e.ErrorText
		if e.Canceled {
			p.network[i].Error = "canceled: " + e.ErrorText
		}
		return
	}
}

func appendBounded[T any](items []T, item T, max int) []T {
	if max <= 0 {
		max = 200
	}
	items = append(items, item)
	if len(items) > max {
		items = items[len(items)-max:]
	}
	return items
}

func remoteText(args []*proto.RuntimeRemoteObject) string {
	parts := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == nil {
			continue
		}
		value := arg.Value.Val()
		if value == nil {
			parts = append(parts, truncate(arg.Description, 1000))
			continue
		}
		if text, ok := value.(string); ok {
			parts = append(parts, truncate(text, 1000))
			continue
		}
		raw, err := json.Marshal(value)
		if err != nil {
			parts = append(parts, truncate(arg.Description, 1000))
			continue
		}
		parts = append(parts, truncate(string(raw), 1000))
	}
	return strings.Join(parts, " ")
}

func parseKey(value string) ([]input.Key, input.Key, error) {
	parts := strings.Split(value, "+")
	if len(parts) == 0 || strings.TrimSpace(parts[len(parts)-1]) == "" {
		return nil, 0, newError(ErrInvalidAction, "key is required", "pass a key such as Enter or Control+A")
	}
	var mods []input.Key
	for _, part := range parts[:len(parts)-1] {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "control", "ctrl":
			mods = append(mods, input.ControlLeft)
		case "alt", "option":
			mods = append(mods, input.AltLeft)
		case "shift":
			mods = append(mods, input.ShiftLeft)
		case "meta", "cmd", "command", "win":
			mods = append(mods, input.MetaLeft)
		default:
			return nil, 0, newError(ErrInvalidAction, "unknown modifier "+part, "use Control/Alt/Shift/Meta")
		}
	}
	key, err := keyByName(parts[len(parts)-1])
	if err != nil {
		return nil, 0, err
	}
	return mods, key, nil
}

func keyByName(name string) (input.Key, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "enter", "return":
		return input.Enter, nil
	case "tab":
		return input.Tab, nil
	case "escape", "esc":
		return input.Escape, nil
	case "backspace":
		return input.Backspace, nil
	case "delete", "del":
		return input.Delete, nil
	case "space":
		return input.Space, nil
	case "arrowup", "up":
		return input.ArrowUp, nil
	case "arrowdown", "down":
		return input.ArrowDown, nil
	case "arrowleft", "left":
		return input.ArrowLeft, nil
	case "arrowright", "right":
		return input.ArrowRight, nil
	case "home":
		return input.Home, nil
	case "end":
		return input.End, nil
	case "pageup", "pgup":
		return input.PageUp, nil
	case "pagedown", "pgdn":
		return input.PageDown, nil
	}
	if len(name) == 1 {
		return input.Key(name[0]), nil
	}
	return 0, newError(ErrInvalidAction, "unknown key "+name, "use Enter/Escape/ArrowUp or a single character")
}

func normalizeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newError(ErrTimeout, "browser action timed out", "increase timeout_ms or retry")
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	return err
}

// navError keeps navigation timeouts distinct: they usually mean the page
// never finished "load" (heavy SPA or long-polling), not that the action was
// slow, and the fix is a different wait_until rather than a bigger timeout.
func navError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return newError(ErrTimeout, "navigation did not finish loading in time", "retry with wait_until=domcontentloaded, or raise timeout_ms")
	}
	return normalizeError(err)
}

func redactURL(raw string) string {
	// Keep URLs useful for debugging while dropping credentials embedded in
	// them. Query strings can carry tokens, so they are omitted from summaries.
	if parsed, err := url.Parse(raw); err == nil {
		parsed.User = nil
		parsed.RawQuery = ""
		parsed.ForceQuery = false
		parsed.Fragment = ""
		raw = parsed.String()
	} else if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	return truncate(raw, 500)
}

const snapshotJS = `(selector, limit) => {
  document.querySelectorAll('[data-adm-ref]').forEach(el => el.removeAttribute('data-adm-ref'));
  const root = selector ? document.querySelector(selector) : document.body;
  if (!root) return [];
  const out = [];
  const roleOf = el => {
    const explicit = el.getAttribute('role');
    if (explicit) return explicit;
    const tag = el.tagName.toLowerCase();
    if (tag === 'a' && el.hasAttribute('href')) return 'link';
    if (tag === 'button') return 'button';
    if (tag === 'select') return 'combobox';
    if (tag === 'textarea') return 'textbox';
    if (tag === 'summary') return 'button';
    if (tag === 'input') {
      const type = (el.getAttribute('type') || 'text').toLowerCase();
      if (type === 'checkbox') return 'checkbox';
      if (type === 'radio') return 'radio';
      if (type === 'submit' || type === 'button' || type === 'reset') return 'button';
      return 'textbox';
    }
    if (el.isContentEditable) return 'textbox';
    return '';
  };
  const nameOf = el => {
    const labelled = el.getAttribute('aria-label') || el.getAttribute('placeholder') || el.getAttribute('title');
    if (labelled && labelled.trim()) return labelled.trim().slice(0, 120);
    if (el.id) {
      const label = document.querySelector('label[for="' + CSS.escape(el.id) + '"]');
      if (label && (label.innerText || '').trim()) return label.innerText.trim().slice(0, 120);
    }
    const fallback = (el.tagName.toLowerCase() === 'input' && el.type === 'password') ? '' : el.value;
    return ((el.innerText || fallback || '') + '').trim().replace(/\s+/g, ' ').slice(0, 120);
  };
  const visible = el => {
    const rect = el.getBoundingClientRect();
    const style = getComputedStyle(el);
    return rect.width > 0 && rect.height > 0 && style.display !== 'none' && style.visibility !== 'hidden';
  };
  const walk = node => {
    if (out.length >= limit) return;
    for (const el of node.children) {
      if (out.length >= limit) return;
      if (el.shadowRoot) walk(el.shadowRoot);
      const role = roleOf(el);
      if (role && visible(el)) {
        const ref = out.length + 1;
        el.setAttribute('data-adm-ref', String(ref));
        const item = { ref, role, name: nameOf(el) };
        const tag = el.tagName.toLowerCase();
        if (tag === 'input' && (el.type === 'checkbox' || el.type === 'radio')) {
          item.value = el.checked ? 'checked' : 'unchecked';
        } else if (tag !== 'input' || el.type !== 'password') {
          if ('value' in el && el.value !== undefined && el.value !== '') item.value = String(el.value).slice(0, 120);
        }
        if (tag === 'a' && el.href) item.href = el.href;
        out.push(item);
      }
      walk(el);
    }
  };
  walk(root);
  return out;
}`
