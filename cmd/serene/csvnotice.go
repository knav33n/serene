package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The screens and the key levels post nothing during the day (user,
// 2026-12-24): once a market's session is over and its CSVs are here, one
// message says where they are. The US files come with the next afternoon's
// pull.

var noticeMarkets = []struct{ key, label, scan, levels string }{
	{"india", "India", "", ""},
	{"us", "US", "us-", "us-"}, // <day>-us-open.csv, us-<day>-alerts.csv
}

// noticeState is the last session told of, by market.
const noticeState = ".notified.json"

// lastSession is the newest day with a close screen in dir. That screen runs
// after the close, so the day's other files are complete.
func lastSession(dir, prefix string) string {
	files, _ := filepath.Glob(filepath.Join(dir, "????-??-??-"+prefix+"close.csv"))
	last := ""
	for _, f := range files {
		last = max(last, filepath.Base(f)[:10])
	}
	return last
}

// csvRows is how many rows a CSV has under its header, -1 without the file.
func csvRows(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return -1
	}
	return max(bytes.Count(b, []byte("\n"))-1, 0)
}

// csvNotice is the message for the sessions not in told, and told with them
// added; "" when there is nothing new. scans and levels may begin with ~.
func csvNotice(scans, levels string, told map[string]string) (string, map[string]string) {
	var b strings.Builder
	next := map[string]string{}
	for _, m := range noticeMarkets {
		next[m.key] = told[m.key]
		day := lastSession(expandHome(scans), m.scan)
		if day <= told[m.key] {
			continue
		}
		next[m.key] = day
		fmt.Fprintf(&b, "\n*%s, %s*\n", m.label, day)
		for _, f := range []struct{ what, path string }{
			{"Key-level events", filepath.Join(levels, m.levels+day+"-alerts.csv")},
			{"Open screen", filepath.Join(scans, day+"-"+m.scan+"open.csv")},
			{"Close screen", filepath.Join(scans, day+"-"+m.scan+"close.csv")},
		} {
			if n := csvRows(expandHome(f.path)); n < 0 {
				fmt.Fprintf(&b, "• %s: no file (`%s`)\n", f.what, f.path)
			} else {
				fmt.Fprintf(&b, "• %s, %d rows: `%s`\n", f.what, n, f.path)
			}
		}
	}
	if b.Len() == 0 {
		return "", next
	}
	return ":open_file_folder: *Market closed: CSVs ready to check*\n" + b.String(), next
}

// postCSVNotice posts csvNotice to SLACK_ALERT_CHANNEL (#generic-serene), each
// session once. Key
// levels have their own pull; when that hasn't brought a session's file, it
// is run here first.
func postCSVNotice(ctx context.Context, scans, levels string) error {
	state := filepath.Join(expandHome(scans), noticeState)
	told := map[string]string{}
	if _, err := readJSONFile(state, &told); err != nil {
		return err
	}
	for _, m := range noticeMarkets {
		day := lastSession(expandHome(scans), m.scan)
		if day > told[m.key] && !fileExists(filepath.Join(expandHome(levels), m.levels+day+"-alerts.csv")) {
			if err := pullHearthCSVs(ctx, "levels", expandHome(levels)); err != nil {
				return err
			}
			break
		}
	}
	text, next := csvNotice(scans, levels, told)
	if text == "" {
		return nil
	}
	client, channel, err := openSlackChannel(ctx, "SLACK_ALERT_CHANNEL")
	if err != nil {
		return err
	}
	if err := client.Post(ctx, channel, text); err != nil {
		return err
	}
	return writeJSONFile(state, next)
}
