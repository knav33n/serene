package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	tgauth "github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/query"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
	"golang.org/x/term"

	"serene/internal/auth"
	"serene/internal/market"
)

// Telegram is read as the user's own account, because a bot sees a channel
// only if its admin adds it. Everything here only reads: no message is sent
// or marked as read. The session file is a full login to the account, so each
// machine logs in for itself with `serene telegram login` and the file is
// never copied (Telegram also drops a login used from two places at once).

const tgSessionFile = "secrets/telegram.session"

func runTelegram(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "login":
		return tgLogin(ctx, args)
	case "chats":
		return tgChats(ctx, args)
	case "day":
		return wetradeDayCmd(ctx, args)
	case "trades":
		return wetradeTradesCmd(ctx, args)
	}
	return fmt.Errorf("unknown command %q: telegram login, chats, day or trades", cmd)
}

func tgClient(sessionFile string) (*telegram.Client, error) {
	if err := auth.LoadDotEnv(".env"); err != nil {
		return nil, err
	}
	id, err := strconv.Atoi(os.Getenv("TELEGRAM_API_ID"))
	hash := os.Getenv("TELEGRAM_API_HASH")
	if err != nil || hash == "" {
		return nil, errors.New("TELEGRAM_API_ID and TELEGRAM_API_HASH aren't in .env: make them at https://my.telegram.org under API development tools")
	}
	if err := os.MkdirAll(filepath.Dir(sessionFile), 0o700); err != nil {
		return nil, err
	}
	return telegram.NewClient(id, hash, telegram.Options{
		SessionStorage: &session.FileStorage{Path: sessionFile},
		NoUpdates:      true,
		Device:         telegram.DeviceConfig{DeviceModel: "serene", SystemVersion: "Linux", AppVersion: "1"},
	}), nil
}

// tgRun connects with the stored login and runs f.
func tgRun(ctx context.Context, sessionFile string, f func(context.Context, *tg.Client) error) error {
	c, err := tgClient(sessionFile)
	if err != nil {
		return err
	}
	return c.Run(ctx, func(ctx context.Context) error {
		st, err := c.Auth().Status(ctx)
		if err != nil {
			return fmt.Errorf("telegram: %w", err)
		}
		if !st.Authorized {
			return errors.New("not logged in to Telegram on this machine: run `serene telegram login`")
		}
		return f(ctx, c.API())
	})
}

func tgLogin(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("telegram login", flag.ContinueOnError)
	file := fs.String("session", tgSessionFile, "where the login is kept")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := tgClient(*file)
	if err != nil {
		return err
	}
	return c.Run(ctx, func(ctx context.Context) error {
		flow := tgauth.NewFlow(tgPrompt{bufio.NewReader(os.Stdin)}, tgauth.SendCodeOptions{})
		if err := c.Auth().IfNecessary(ctx, flow); err != nil {
			return fmt.Errorf("telegram login: %w", err)
		}
		fmt.Printf("Logged in; the login is in %s. Next: serene telegram chats\n", *file)
		return nil
	})
}

// tgPrompt asks for the login on the terminal.
type tgPrompt struct{ in *bufio.Reader }

func (p tgPrompt) ask(label string) (string, error) {
	fmt.Print(label)
	s, err := p.in.ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || s == "") {
		return "", err
	}
	return strings.TrimSpace(s), nil
}

func (p tgPrompt) Phone(context.Context) (string, error) {
	return p.ask("Phone number with country code (+91…): ")
}

func (p tgPrompt) Code(context.Context, *tg.AuthSentCode) (string, error) {
	return p.ask("Code Telegram just sent you: ")
}

func (p tgPrompt) Password(context.Context) (string, error) {
	fmt.Print("Two-step verification password (not shown): ")
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	return string(b), err
}

func (tgPrompt) AcceptTermsOfService(context.Context, tg.HelpTermsOfService) error {
	return errors.New("this number has no Telegram account yet")
}

func (tgPrompt) SignUp(context.Context) (tgauth.UserInfo, error) {
	return tgauth.UserInfo{}, errors.New("this number has no Telegram account yet")
}

type tgChat struct {
	ID    int64
	Title string
	Kind  string
	Peer  tg.InputPeerClass
}

// tgChatList is every channel and group the account is in.
func tgChatList(ctx context.Context, api *tg.Client) ([]tgChat, error) {
	var out []tgChat
	err := query.GetDialogs(api).BatchSize(100).ForEach(ctx, func(_ context.Context, e dialogs.Elem) error {
		switch p := e.Peer.(type) {
		case *tg.InputPeerChannel:
			if c, ok := e.Entities.Channel(p.ChannelID); ok {
				kind := "group"
				if c.Broadcast {
					kind = "channel"
				}
				out = append(out, tgChat{p.ChannelID, c.Title, kind, p})
			}
		case *tg.InputPeerChat:
			if c, ok := e.Entities.Chat(p.ChatID); ok {
				out = append(out, tgChat{p.ChatID, c.Title, "group", p})
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("telegram chats: %w", err)
	}
	return out, nil
}

func tgChats(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("telegram chats", flag.ContinueOnError)
	file := fs.String("session", tgSessionFile, "where the login is kept")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return tgRun(ctx, *file, func(ctx context.Context, api *tg.Client) error {
		chats, err := tgChatList(ctx, api)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, c := range chats {
			fmt.Fprintf(w, "%d\t%s\t%s\n", c.ID, c.Kind, c.Title)
		}
		return w.Flush()
	})
}

// tgFind is the chat with that id, or the only one with that title (a channel
// before a group, as a channel's discussion group can share its name).
func tgFind(chats []tgChat, want string) (tgChat, error) {
	var hits []tgChat
	for _, kind := range []string{"channel", "group"} {
		for _, c := range chats {
			if c.Kind == kind && (strconv.FormatInt(c.ID, 10) == want || strings.EqualFold(strings.TrimSpace(c.Title), want)) {
				hits = append(hits, c)
			}
		}
		if len(hits) > 0 {
			break
		}
	}
	switch len(hits) {
	case 0:
		return tgChat{}, fmt.Errorf("the Telegram account is in no channel or group %q: see serene telegram chats", want)
	case 1:
		return hits[0], nil
	}
	return tgChat{}, fmt.Errorf("%d Telegram chats are called %q: use the id from serene telegram chats", len(hits), want)
}

// tgPost is one message of a channel.
type tgPost struct {
	ID   int       `json:"id"`
	Time time.Time `json:"time"`
	Text string    `json:"text,omitempty"`
	// File is the saved picture's name in the day's directory.
	File string `json:"file,omitempty"`
	// Media is what came with the post that wasn't saved (not a picture).
	Media string `json:"media,omitempty"`
	// Was has the texts before each edit.
	Was     []string `json:"was,omitempty"`
	Deleted bool     `json:"deleted,omitempty"`
}

// tgDay is the chat's posts of one IST day, oldest first, with their pictures
// saved in dir. A picture already there isn't downloaded again.
func tgDay(ctx context.Context, api *tg.Client, chat tgChat, day market.Date, dir string) ([]tgPost, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	from, to := day.At(0, 0), day.AddDays(1).At(0, 0)
	it := query.Messages(api).GetHistory(chat.Peer).BatchSize(50).OffsetDate(int(to.Unix())).Iter()
	var out []tgPost
	for it.Next(ctx) {
		e := it.Value()
		at := time.Unix(int64(e.Msg.GetDate()), 0).In(market.IST)
		if at.Before(from) {
			break
		}
		m, ok := e.Msg.(*tg.Message) // the rest are joins, pins and the like
		if !ok || !at.Before(to) {
			continue
		}
		p := tgPost{ID: m.ID, Time: at, Text: strings.TrimSpace(m.Message)}
		if f, ok := e.File(); ok {
			if ext := imageExt(f.MIMEType); ext == "" {
				p.Media = f.MIMEType
			} else {
				p.File = fmt.Sprintf("%d%s", m.ID, ext)
				// A picture replaced by an edit gets a new name, so the first one is kept.
				if m.EditDate != 0 && !m.EditHide {
					p.File = fmt.Sprintf("%d-%d%s", m.ID, m.EditDate, ext)
				}
				path := filepath.Join(dir, p.File)
				if !fileExists(path) {
					if _, err := downloader.NewDownloader().Download(api, f.Location).ToPath(ctx, path+".part"); err != nil {
						return nil, fmt.Errorf("telegram picture %d: %w", m.ID, err)
					}
					if err := os.Rename(path+".part", path); err != nil {
						return nil, err
					}
				}
			}
		}
		out = append(out, p)
	}
	if err := it.Err(); err != nil {
		return nil, fmt.Errorf("telegram history: %w", err)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func imageExt(mime string) string {
	return map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp"}[mime]
}

// mergePosts brings the stored posts up to date with the fetched ones: an edit
// keeps the old text in Was, and a post no longer there is marked deleted, not
// dropped. It reports whether anything changed.
func mergePosts(have, got []tgPost) ([]tgPost, bool) {
	out, changed := append([]tgPost(nil), have...), false
	at := map[int]int{}
	for i, p := range out {
		at[p.ID] = i
	}
	seen := map[int]bool{}
	for _, g := range got {
		seen[g.ID] = true
		i, ok := at[g.ID]
		if !ok {
			out, changed = append(out, g), true
			continue
		}
		h := &out[i]
		if h.Text != g.Text {
			h.Was = append(h.Was, h.Text)
			h.Text, changed = g.Text, true
		}
		if h.File != g.File || h.Media != g.Media || h.Deleted {
			h.File, h.Media, h.Deleted, changed = g.File, g.Media, false, true
		}
	}
	for i := range out {
		if !seen[out[i].ID] && !out[i].Deleted {
			out[i].Deleted, changed = true, true
		}
	}
	return out, changed
}
