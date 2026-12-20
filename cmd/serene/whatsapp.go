package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"serene/internal/market"
)

// WhatsApp has no way to read a group as one of its members, so this reads
// WhatsApp Web in a real Chrome, in a profile of its own where the user has
// scanned the QR code. It opens each chat, scrolls up and saves what the page
// shows; it sends nothing. Opening the chat does mark it as read. The profile
// is a full login to the account: it stays on this machine, outside the repo
// and the backups. Run by hand, not on a timer (the user's choice).

const (
	waURL  = "https://web.whatsapp.com/"
	waFile = "whatsapp.json"
)

// waSource is a chat that one run reads, and its directory under ~/INSIGHTS.
type waSource struct {
	Chat, Dir string
	Channel   bool // in the Channels tab, not the chat list
}

var waSources = []waSource{
	{Chat: "The Trader’s Edge: Trial", Dir: "traders-edge"},
	{Chat: "Multi-Asset Trading with SD", Dir: "multi-asset-sd", Channel: true},
}

//go:embed whatsapp.js
var waScript string

func runWhatsApp(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "login":
		return waLogin(ctx)
	case "day", "all":
		return waFetch(ctx, cmd == "all", args)
	}
	return fmt.Errorf("unknown command %q: whatsapp login, day or all", cmd)
}

func waProfile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".local/share/serene/whatsapp-chrome")
	return dir, os.MkdirAll(dir, 0o700)
}

func waLogin(ctx context.Context) error {
	dir, err := waProfile()
	if err != nil {
		return err
	}
	fmt.Println("Scan the QR code (phone: WhatsApp, Settings, Linked devices), wait for the chats to load, then close the window.")
	return exec.CommandContext(ctx, "google-chrome", "--user-data-dir="+dir, "--no-first-run",
		"--no-default-browser-check", "--new-window", waURL).Run()
}

// chromePage is one Chrome tab, driven over a pipe: unlike a debugging port,
// no other program on the machine can use it.
type chromePage struct {
	cmd     *exec.Cmd
	in      *os.File
	session string
	gone    chan struct{}

	mu    sync.Mutex
	last  int
	calls map[int]chan chromeReply
}

type chromeReply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func openChrome(ctx context.Context, profile string) (*chromePage, error) {
	toR, toW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	fromR, fromW, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, toR.Close(), toW.Close())
	}
	cmd := exec.Command("google-chrome", "--user-data-dir="+profile, "--no-first-run", "--no-default-browser-check",
		"--remote-debugging-pipe", "--window-size=1300,950", "about:blank")
	cmd.ExtraFiles = []*os.File{toR, fromW} // Chrome's 3 and 4
	err = cmd.Start()
	toR.Close()
	fromW.Close()
	if err != nil {
		toW.Close()
		fromR.Close()
		return nil, err
	}
	p := &chromePage{cmd: cmd, in: toW, gone: make(chan struct{}), calls: map[int]chan chromeReply{}}
	go p.read(fromR)

	var targets struct {
		TargetInfos []struct{ TargetID, Type string }
	}
	if err := p.call(ctx, "Target.getTargets", nil, &targets); err != nil {
		p.close()
		return nil, fmt.Errorf("%w (is a WhatsApp Chrome window from before still open? Close it)", err)
	}
	for _, t := range targets.TargetInfos {
		if t.Type == "page" {
			var at struct{ SessionID string }
			if err := p.call(ctx, "Target.attachToTarget", map[string]any{"targetId": t.TargetID, "flatten": true}, &at); err != nil {
				p.close()
				return nil, err
			}
			p.session = at.SessionID
			return p, nil
		}
	}
	p.close()
	return nil, errors.New("Chrome opened no page")
}

func (p *chromePage) read(r io.ReadCloser) {
	defer close(p.gone)
	defer r.Close()
	br := bufio.NewReaderSize(r, 1<<16)
	for {
		b, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		var m chromeReply
		if json.Unmarshal(b[:len(b)-1], &m) != nil || m.ID == 0 {
			continue // an event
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

func (p *chromePage) call(ctx context.Context, method string, params map[string]any, out any) error {
	c := make(chan chromeReply, 1)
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

// eval runs JavaScript in the page, waits for its promise and decodes the value.
func (p *chromePage) eval(ctx context.Context, js string, out any) error {
	var r struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails *struct {
			Text      string
			Exception struct{ Description string }
		}
	}
	if err := p.call(ctx, "Runtime.evaluate", map[string]any{"expression": js, "awaitPromise": true, "returnByValue": true}, &r); err != nil {
		return err
	}
	if e := r.ExceptionDetails; e != nil {
		return fmt.Errorf("WhatsApp page: %s %s", e.Text, e.Exception.Description)
	}
	if out == nil || len(r.Result.Value) == 0 {
		return nil
	}
	return json.Unmarshal(r.Result.Value, out)
}

func (p *chromePage) click(ctx context.Context, x, y float64) error {
	for _, t := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
		ev := map[string]any{"type": t, "x": x, "y": y}
		if t != "mouseMoved" {
			ev["button"], ev["clickCount"] = "left", 1
		}
		if err := p.call(ctx, "Input.dispatchMouseEvent", ev, nil); err != nil {
			return err
		}
	}
	return nil
}

// close asks Chrome to quit, so that it saves the login, and waits for it.
func (p *chromePage) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = p.call(ctx, "Browser.close", nil, nil)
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

// waRow is a message as the page shows it. Kind is post, notice (joins and the
// like) or blank, when the page has emptied it because it is off the screen.
type waRow struct {
	ID, Day, Kind, Pre, From, Time, Text, Quote string
	More, Hidden                                bool
	Images                                      []bool
}

// waPost is one message in a day's whatsapp.json.
type waPost struct {
	ID    string    `json:"id"`
	Time  time.Time `json:"time"`
	From  string    `json:"from,omitempty"`
	Text  string    `json:"text,omitempty"`
	Quote string    `json:"quote,omitempty"` // the message it answers
	Files []string  `json:"files,omitempty"`
	// Missing says what came with the post and wasn't saved.
	Missing string   `json:"missing,omitempty"`
	Was     []string `json:"was,omitempty"` // the texts before each edit
}

// waDate reads a date divider: Today, Yesterday, a weekday of the last week or
// 17/12/2026.
func waDate(label string, today market.Date) (market.Date, bool) {
	switch strings.ToLower(label) {
	case "":
		return market.Date{}, false
	case "today":
		return today, true
	case "yesterday":
		return today.AddDays(-1), true
	}
	for i := 2; i <= 7; i++ {
		if d := today.AddDays(-i); strings.EqualFold(label, d.At(0, 0).Weekday().String()) {
			return d, true
		}
	}
	t, err := time.ParseInLocation("2/1/2006", label, market.IST)
	if err != nil {
		return market.Date{}, false
	}
	d, err := market.ParseDate(t.Format(time.DateOnly))
	return d, err == nil
}

var waPre = regexp.MustCompile(`(?s)^\[([^,\]]+), (\d{1,2}/\d{1,2}/\d{4})\] (.*?):\s*$`)

// waWhen is when a row was posted and by whom. Only messages with text carry
// their date; a bare picture takes it from the divider above, so it isn't
// known until that has been scrolled to.
func waWhen(r waRow, today market.Date) (at time.Time, from string, ok bool) {
	clock, label, from := r.Time, r.Day, r.From
	if m := waPre.FindStringSubmatch(r.Pre); m != nil {
		clock, label, from = m[1], m[2], m[3]
	}
	day, ok := waDate(label, today)
	if !ok {
		return time.Time{}, from, false
	}
	for _, layout := range []string{"15:04", "3:04 pm"} {
		if t, err := time.Parse(layout, strings.ToLower(strings.ReplaceAll(clock, "\u202f", " "))); err == nil {
			return day.At(t.Hour(), t.Minute()), from, true
		}
	}
	return time.Time{}, from, false
}

// waSeen is every message met on the way up, oldest first.
type waSeen struct {
	order []string
	row   map[string]waRow
}

// add takes in what the page shows now. A message keeps the most that was seen of it.
func (s *waSeen) add(rows []waRow) {
	if s.row == nil {
		s.row = map[string]waRow{}
	}
	at := 0 // new ones go before the next known one
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		old, known := s.row[r.ID]
		if known {
			at = slices.Index(s.order, r.ID)
		} else {
			if len(s.row) == 0 {
				at = 0
			}
			s.order = slices.Insert(s.order, at, r.ID)
		}
		if known && (r.Kind == "blank" || old.Kind != "blank") {
			fill := func(a *string, b string) {
				if *a == "" {
					*a = b
				}
			}
			if r.Kind != "blank" && (old.More || len(r.Text) > len(old.Text)) {
				old.Text, old.More = r.Text, r.More
			}
			fill(&old.Day, r.Day)
			fill(&old.From, r.From)
			r = old
		} else if known && r.Day == "" {
			r.Day = old.Day
		}
		s.row[r.ID] = r
	}
}

// waSpan is the days to save; a zero end is open.
type waSpan struct{ from, to market.Date }

func (s waSpan) has(d market.Date) bool {
	return !d.Before(s.from) && (s.to == market.Date{} || !s.to.Before(d))
}

func waFetch(ctx context.Context, all bool, args []string) error {
	fs := flag.NewFlagSet("whatsapp", flag.ContinueOnError)
	only := fs.String("only", "", "read one source: traders-edge or multi-asset-sd; both when empty")
	since := fs.String("since", "", "all: the first day to read")
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := fs.String("dir", filepath.Join(home, "INSIGHTS"), "where each source has its directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	today := market.DateOf(time.Now())
	span := waSpan{today, today}
	switch {
	case all && fs.NArg() > 0 || fs.NArg() > 1:
		return errors.New("whatsapp all takes no date, whatsapp day at most one")
	case !all && *since != "":
		return errors.New("--since goes with whatsapp all")
	case all:
		span = waSpan{}
		if *since != "" {
			if span.from, err = market.ParseDate(*since); err != nil {
				return err
			}
		}
	case fs.NArg() == 1:
		day, err := market.ParseDate(fs.Arg(0))
		if err != nil {
			return err
		}
		span = waSpan{day, day}
	}
	var sources []waSource
	for _, s := range waSources {
		if *only == "" || *only == s.Dir {
			sources = append(sources, s)
		}
	}
	if len(sources) == 0 {
		return fmt.Errorf("no WhatsApp source %q", *only)
	}
	profile, err := waProfile()
	if err != nil {
		return err
	}
	p, err := openChrome(ctx, profile)
	if err != nil {
		return err
	}
	defer p.close()
	// One source's failure doesn't cost the other's posts.
	var errs []error
	for _, s := range sources {
		fmt.Println(s.Chat)
		if err := waReadChat(ctx, p, s, filepath.Join(*dir, s.Dir), span, today); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.Chat, err))
		}
	}
	return errors.Join(errs...)
}

// waReadChat opens one source, scrolls up to the span's first day and saves its posts.
func waReadChat(ctx context.Context, p *chromePage, src waSource, dir string, span waSpan, today market.Date) error {
	if err := waOpen(ctx, p, src); err != nil {
		return err
	}

	seen, pics := &waSeen{}, &waPics{dir: dir, have: map[string]string{}, failed: map[string]bool{}}
	if err := pics.load(); err != nil {
		return err
	}
	// read takes in the page as it is now, with its pictures.
	read := func() ([]waRow, error) {
		var rows []waRow
		if err := p.eval(ctx, "serene.rows()", &rows); err != nil {
			return nil, err
		}
		cut := false
		for _, r := range rows {
			if r.More {
				cut = true
				if err := p.eval(ctx, "serene.more("+jsString(r.ID)+")", nil); err != nil {
					return nil, err
				}
			}
		}
		if cut {
			if err := p.eval(ctx, "serene.rows()", &rows); err != nil {
				return nil, err
			}
		}
		seen.add(rows)
		for _, r := range rows {
			if d, ok := waDate(r.Day, today); ok && !span.has(d) {
				continue
			}
			for n := range r.Images {
				if err := pics.get(ctx, p, r.ID, n); err != nil {
					return nil, err
				}
			}
		}
		return rows, nil
	}
	stuck := map[string]bool{}
	for idle := 0; idle < 2; {
		rows, err := read()
		if err != nil {
			return err
		}
		// The page empties messages that are off the screen: show those not yet
		// read, from the bottom up, which also leaves the page at the top one.
		for {
			id := ""
			for _, r := range slices.Backward(rows) {
				d, ok := waDate(r.Day, today)
				if seen.row[r.ID].Kind == "blank" && !stuck[r.ID] && (!ok || span.has(d)) {
					id = r.ID
					break
				}
			}
			if id == "" {
				break
			}
			var drawn bool
			if err := p.eval(ctx, "serene.show("+jsString(id)+")", &drawn); err != nil {
				return err
			}
			if rows, err = read(); err != nil {
				return err
			}
			stuck[id] = seen.row[id].Kind == "blank"
		}
		if slices.ContainsFunc(rows, func(r waRow) bool {
			d, ok := waDate(r.Day, today)
			return ok && d.Before(span.from)
		}) {
			break
		}
		var more bool
		if err := p.eval(ctx, "serene.up()", &more); err != nil {
			return err
		}
		if more {
			idle = 0
		} else {
			idle++
		}
	}
	return waSave(seen, pics, today, span)
}

func waOpen(ctx context.Context, p *chromePage, src waSource) error {
	// This returns once the new page is in place; the script has to come after it.
	if err := p.call(ctx, "Page.navigate", map[string]any{"url": waURL}, nil); err != nil {
		return err
	}
	if err := p.eval(ctx, waScript, nil); err != nil {
		return err
	}
	var state string
	if err := p.eval(ctx, "serene.start()", &state); err != nil {
		return err
	}
	switch state {
	case "list":
	case "login":
		return errors.New("WhatsApp Web is logged out: run `serene whatsapp login`")
	default:
		return errors.New("WhatsApp Web didn't load its chats in 90 seconds")
	}
	var at *struct{ X, Y float64 }
	if src.Channel {
		if err := p.eval(ctx, "serene.channels()", &at); err != nil {
			return err
		}
		if at == nil {
			return errors.New("no Channels button: WhatsApp may have changed its page")
		}
		if err := p.click(ctx, at.X, at.Y); err != nil {
			return err
		}
		at = nil
	}
	if err := p.eval(ctx, fmt.Sprintf("serene.find(%s,%t)", jsString(src.Chat), src.Channel), &at); err != nil {
		return err
	}
	if at == nil {
		return errors.New("it isn't in WhatsApp's list (a channel has to be followed)")
	}
	if err := p.click(ctx, at.X, at.Y); err != nil {
		return err
	}
	var ok bool
	if err := p.eval(ctx, "serene.opened("+jsString(src.Chat)+")", &ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("it didn't open: WhatsApp may have changed its page")
	}
	if err := p.eval(ctx, "serene.bottom()", &ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("the chat's newest messages didn't finish loading")
	}
	return nil
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// waPics saves pictures. They are fetched before their day is known, so they
// wait in memory until waSave puts them in the day's directory.
type waPics struct {
	dir    string
	have   map[string]string // id/n -> file name, saved by an earlier run
	got    map[string]waPic
	failed map[string]bool
}

type waPic struct {
	ext  string
	data []byte
}

func waPicKey(id string, n int) string { return fmt.Sprintf("%s/%d", id, n) }

// load finds the pictures earlier runs saved.
func (w *waPics) load() error {
	w.got = map[string]waPic{}
	files, err := filepath.Glob(filepath.Join(w.dir, "*", waFile))
	if err != nil {
		return err
	}
	for _, f := range files {
		posts, err := waRead(f)
		if err != nil {
			return err
		}
		for _, p := range posts {
			for n, name := range p.Files {
				if name != "" && fileExists(filepath.Join(filepath.Dir(f), name)) {
					w.have[waPicKey(p.ID, n)] = name
				}
			}
		}
	}
	return nil
}

func (w *waPics) get(ctx context.Context, p *chromePage, id string, n int) error {
	key := waPicKey(id, n)
	if _, ok := w.got[key]; ok || w.have[key] != "" || w.failed[key] {
		return nil
	}
	var img *struct{ Type, Data string }
	if err := p.eval(ctx, fmt.Sprintf("serene.image(%s,%d)", jsString(id), n), &img); err != nil {
		return err
	}
	if img == nil || imageExt(img.Type) == "" {
		w.failed[key] = true
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil {
		return err
	}
	w.got[key] = waPic{imageExt(img.Type), b}
	return nil
}

func waRead(path string) ([]waPost, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []waPost
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}

// waMerge brings the stored posts up to date. Nothing is dropped: an edit (or
// a deletion, which WhatsApp shows as a text) keeps the old text in Was.
func waMerge(have, got []waPost) []waPost {
	old := map[string]waPost{}
	for _, p := range have {
		old[p.ID] = p
	}
	out := make([]waPost, 0, len(have)+len(got))
	for _, p := range got {
		if h, ok := old[p.ID]; ok {
			p.Was = h.Was
			if h.Text != p.Text {
				p.Was = append(p.Was, h.Text)
			}
			if len(p.Files) < len(h.Files) {
				p.Files = h.Files
			}
			if p.From == "" {
				p.From = h.From
			}
			delete(old, p.ID)
		}
		out = append(out, p)
	}
	for _, p := range have {
		if _, ok := old[p.ID]; ok {
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(a, b waPost) int { return a.Time.Compare(b.Time) })
	return out
}

func waSave(seen *waSeen, pics *waPics, today market.Date, span waSpan) error {
	days := map[string][]waPost{}
	undated, unread := 0, 0
	for _, id := range seen.order {
		r := seen.row[id]
		if r.Kind == "notice" {
			continue
		}
		if r.Kind == "blank" {
			if d, ok := waDate(r.Day, today); !ok || span.has(d) {
				unread++
			}
			continue
		}
		at, from, ok := waWhen(r, today)
		if !ok {
			undated++
			continue
		}
		d := market.DateOf(at)
		if !span.has(d) {
			continue
		}
		p := waPost{ID: id, Time: at, From: from, Text: r.Text, Quote: r.Quote}
		var missing []string
		for n := range r.Images {
			key := waPicKey(id, n)
			name := pics.have[key]
			if pic, ok := pics.got[key]; ok {
				name = fmt.Sprintf("wa-%s-%s", at.Format("1504"), id)
				if n > 0 {
					name += fmt.Sprintf("-%d", n+1)
				}
				name += pic.ext
				dir := filepath.Join(pics.dir, d.String())
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
				if err := writeWhole(filepath.Join(dir, name), pic.data); err != nil {
					return err
				}
			}
			if name == "" {
				missing = append(missing, fmt.Sprintf("picture %d didn't download", n+1))
			}
			p.Files = append(p.Files, name)
		}
		if r.Hidden {
			missing = append(missing, "more pictures in the album")
		}
		if r.More {
			missing = append(missing, "the rest of the text")
		}
		if p.Text == "" && len(p.Files) == 0 {
			missing = append(missing, "not a text or a picture")
		}
		p.Missing = strings.Join(missing, "; ")
		days[d.String()] = append(days[d.String()], p)
	}
	if len(days) == 0 {
		if undated+unread > 0 {
			return fmt.Errorf("no posts saved: %d without a date, %d not read; WhatsApp may have changed its page", undated, unread)
		}
		fmt.Println("No posts.")
		return nil
	}
	names := make([]string, 0, len(days))
	for d := range days {
		names = append(names, d)
	}
	slices.Sort(names)
	for _, d := range names {
		path := filepath.Join(pics.dir, d, waFile)
		have, err := waRead(path)
		if err != nil {
			return err
		}
		posts := waMerge(have, days[d])
		b, err := json.MarshalIndent(posts, "", "  ")
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := writeWhole(path, append(b, '\n')); err != nil {
			return err
		}
		n := 0
		for _, p := range posts {
			for _, f := range p.Files {
				if f != "" {
					n++
				}
			}
		}
		fmt.Printf("%s: %d posts, %d pictures -> %s\n", d, len(posts), n, filepath.Dir(path))
		for _, p := range posts {
			if p.Missing != "" {
				fmt.Printf("  %s %s: %s\n", p.Time.Format("15:04"), p.From, p.Missing)
			}
		}
	}
	if unread > 0 || span.from != span.to && undated > 0 {
		return fmt.Errorf("saved, but %d messages weren't read and %d have no date: run it again", unread, undated)
	}
	return nil
}

// writeWhole writes a file so that a stopped run leaves no half of it.
func writeWhole(path string, b []byte) error {
	if err := os.WriteFile(path+".part", b, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".part", path)
}
