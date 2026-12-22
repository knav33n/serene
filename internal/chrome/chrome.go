// Package chrome drives one Chrome tab over the DevTools protocol, through a
// pipe: unlike a debugging port, no other program on the machine can use it.
package chrome

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Options says how to start Chrome.
type Options struct {
	Bin      string   // the executable; Find's when empty
	Profile  string   // --user-data-dir
	Headless bool     // no window
	Args     []string // more flags
	// OnEvent gets every protocol event (method and params), on the reading
	// goroutine: it must not block, nor call the page.
	OnEvent func(method string, params json.RawMessage)
}

// Page is one tab.
type Page struct {
	cmd     *exec.Cmd
	in      *os.File
	session string
	gone    chan struct{}
	onEvent func(string, json.RawMessage)

	mu    sync.Mutex
	last  int
	calls map[int]chan reply
}

type reply struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Find returns the first Chrome or Chromium on the PATH (or SERENE_CHROME).
func Find() (string, error) {
	if v := os.Getenv("SERENE_CHROME"); v != "" {
		return v, nil
	}
	for _, name := range []string{"google-chrome", "chromium", "chromium-browser", "/snap/bin/chromium"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no Chrome or Chromium found (set SERENE_CHROME)")
}

// Open starts Chrome and attaches to its first tab.
func Open(ctx context.Context, o Options) (*Page, error) {
	bin := o.Bin
	if bin == "" {
		var err error
		if bin, err = Find(); err != nil {
			return nil, err
		}
	}
	toR, toW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	fromR, fromW, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, toR.Close(), toW.Close())
	}
	args := []string{"--user-data-dir=" + o.Profile, "--no-first-run", "--no-default-browser-check", "--remote-debugging-pipe"}
	if o.Headless {
		args = append(args, "--headless=new", "--disable-gpu")
	}
	args = append(append(args, o.Args...), "about:blank")
	cmd := exec.Command(bin, args...)
	cmd.ExtraFiles = []*os.File{toR, fromW} // Chrome's 3 and 4
	err = cmd.Start()
	toR.Close()
	fromW.Close()
	if err != nil {
		toW.Close()
		fromR.Close()
		return nil, err
	}
	p := &Page{cmd: cmd, in: toW, gone: make(chan struct{}), calls: map[int]chan reply{}, onEvent: o.OnEvent}
	go p.read(fromR)

	var targets struct {
		TargetInfos []struct{ TargetID, Type string }
	}
	if err := p.Call(ctx, "Target.getTargets", nil, &targets); err != nil {
		p.Close()
		return nil, fmt.Errorf("%w (is a Chrome window on this profile still open? Close it)", err)
	}
	for _, t := range targets.TargetInfos {
		if t.Type == "page" {
			var at struct{ SessionID string }
			if err := p.Call(ctx, "Target.attachToTarget", map[string]any{"targetId": t.TargetID, "flatten": true}, &at); err != nil {
				p.Close()
				return nil, err
			}
			p.session = at.SessionID
			return p, nil
		}
	}
	p.Close()
	return nil, errors.New("Chrome opened no page")
}

func (p *Page) read(r io.ReadCloser) {
	defer close(p.gone)
	defer r.Close()
	br := bufio.NewReaderSize(r, 1<<16)
	for {
		b, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		var m reply
		if json.Unmarshal(b[:len(b)-1], &m) != nil {
			continue
		}
		if m.ID == 0 {
			if p.onEvent != nil && m.Method != "" {
				p.onEvent(m.Method, m.Params)
			}
			continue
		}
		p.mu.Lock()
		c := p.calls[m.ID]
		delete(p.calls, m.ID)
		p.mu.Unlock()
		if c != nil {
			c <- m
		}
	}
}

// Call sends one protocol command and decodes its result into out.
func (p *Page) Call(ctx context.Context, method string, params map[string]any, out any) error {
	c := make(chan reply, 1)
	p.mu.Lock()
	p.last++
	id := p.last
	p.calls[id] = c
	req := map[string]any{"id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	if p.session != "" && !strings.HasPrefix(method, "Browser.") {
		req["sessionId"] = p.session
	}
	b, err := json.Marshal(req)
	if err == nil {
		_, err = p.in.Write(append(b, 0))
	}
	p.mu.Unlock()
	if err != nil {
		return fmt.Errorf("chrome %s: %w", method, err)
	}
	select {
	case m := <-c:
		if m.Error != nil {
			return fmt.Errorf("chrome %s: %s", method, m.Error.Message)
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(m.Result, out)
	case <-p.gone:
		return fmt.Errorf("chrome %s: the window closed", method)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Eval runs JavaScript in the page, waits for its promise and decodes the value.
func (p *Page) Eval(ctx context.Context, js string, out any) error {
	var r struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails *struct {
			Text      string
			Exception struct{ Description string }
		}
	}
	if err := p.Call(ctx, "Runtime.evaluate", map[string]any{"expression": js, "awaitPromise": true, "returnByValue": true}, &r); err != nil {
		return err
	}
	if e := r.ExceptionDetails; e != nil {
		return fmt.Errorf("page script: %s %s", e.Text, e.Exception.Description)
	}
	if out == nil || len(r.Result.Value) == 0 {
		return nil
	}
	return json.Unmarshal(r.Result.Value, out)
}

// Click clicks at a point in the page.
func (p *Page) Click(ctx context.Context, x, y float64) error {
	for _, t := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
		ev := map[string]any{"type": t, "x": x, "y": y}
		if t != "mouseMoved" {
			ev["button"], ev["clickCount"] = "left", 1
		}
		if err := p.Call(ctx, "Input.dispatchMouseEvent", ev, nil); err != nil {
			return err
		}
	}
	return nil
}

// Type types text into whatever has the focus, as a keyboard would.
func (p *Page) Type(ctx context.Context, text string) error {
	return p.Call(ctx, "Input.insertText", map[string]any{"text": text}, nil)
}

// Close asks Chrome to quit, so that it saves its profile, and waits for it.
func (p *Page) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = p.Call(ctx, "Browser.close", nil, nil)
	done := make(chan struct{})
	go func() { _ = p.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		<-done
	}
	p.in.Close()
}

// JSString is s as a JavaScript string literal.
func JSString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
