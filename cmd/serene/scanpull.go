package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/slack"
)

// runScanPull is `serene scan pull`, run here, not on hearth: it copies
// hearth's scan CSVs (data/scans) into dest, the way `ticks pull` does: hearth
// packs them and uploads the pack with a URL presigned here, since its role
// can't PutObject. The files stay on hearth (a few KB a day); every run copies
// them all, so a missed run is caught up by the next.
//
// With --slack it then posts to #generic-serene the day's one message about the screens and the
// key levels: where each market's CSVs are (csvNotice).
func runScanPull(ctx context.Context, args []string) error {
	return runCSVPull(ctx, args, "scan pull", "~/INSIGHTS/scans", map[string]string{"scans": ""}, func(dest string) error {
		return postCSVNotice(ctx, dest, "~/INSIGHTS/levels")
	})
}

// runNear52Pull is `serene near52 pull`: the same for the stocks near their
// 52-week high. Hearth deletes these after 30 days; the copies here are kept.
func runNear52Pull(ctx context.Context, args []string) error {
	return runCSVPull(ctx, args, "near52 pull", "~/INSIGHTS/near52", map[string]string{"equities/near52": "india", "us/near52": "us"}, nil)
}

// runCSVPull copies each of hearth's data/<sub> into its folder under dest,
// then with --slack calls after, if given.
func runCSVPull(ctx context.Context, args []string, name, dir string, subs map[string]string, after func(dest string) error) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	dest := fs.String("dest", dir, "where the CSVs go")
	useSlack := fs.Bool("slack", false, "post a failure to SLACK_ALERT_CHANNEL (from .env)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var err error
	for sub, to := range subs {
		err = errors.Join(err, pullHearthCSVs(ctx, sub, filepath.Join(expandHome(*dest), to)))
	}
	if err == nil && *useSlack && after != nil {
		err = after(*dest)
	}
	if err != nil && *useSlack {
		if lerr := auth.LoadDotEnv(".env"); lerr != nil || os.Getenv("SLACK_TOKEN") == "" {
			fmt.Fprintln(os.Stderr, name+": no Slack:", lerr)
		} else {
			postAlert(ctx, slack.New(os.Getenv("SLACK_TOKEN")), os.Getenv("SLACK_CHANNEL"),
				fmt.Sprintf(":x: *%s failed:* %v\nThe CSVs stay on hearth for the next run. If AWS's login expired: `aws sso login --profile iac`, then `serene %s`.", name, err, name))
		}
	}
	return err
}

// pullHearthCSVs copies the CSVs of hearth's data/<sub> into dest, flat.
func pullHearthCSVs(ctx context.Context, sub, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	account, err := awsCLI(ctx, "sts", "get-caller-identity", "--query", "Account", "--output", "text")
	if err != nil {
		return err
	}
	run := time.Now().UTC().Format("20060102T150405Z")
	bucket, key := "serene-"+account, sub+"pull/"+run+".tgz"
	putURL, err := presignPut(ctx, bucket, key, time.Hour)
	if err != nil {
		return err
	}
	script := "set -e; cd /home/serene/app/data; if [ ! -d " + sub + " ]; then echo 'no " + sub + " yet'; exit 0; fi; " +
		"t=$(mktemp); find " + sub + " -maxdepth 1 -name '*.csv' -type f | tar -czf $t -T -; curl -fsS --retry 3 -T $t " + shellQuote(putURL) + "; rm -f $t; echo packed"
	out, err := hearthRun(ctx, "serene "+sub+" pull "+run, script, 5*time.Minute)
	if err != nil {
		fmt.Print(out)
		return err
	}
	if !strings.Contains(out, "packed") {
		fmt.Print(out)
		return nil
	}
	tmp, err := os.MkdirTemp(dest, ".incoming-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	pack := filepath.Join(tmp, "pack.tgz")
	if _, err := awsCLI(ctx, "s3", "cp", "s3://"+bucket+"/"+key, pack, "--only-show-errors"); err != nil {
		return err
	}
	if _, err := awsCLI(ctx, "s3", "rm", "s3://"+bucket+"/"+key, "--only-show-errors"); err != nil {
		fmt.Fprintln(os.Stderr, sub, "pull:", err)
	}
	n, changed, err := unpackCSVs(pack, sub, dest)
	if err != nil {
		return err
	}
	fmt.Printf("%d %s CSV(s) on hearth, %d new or changed, in %s\n", n, sub, changed, dest)
	return nil
}

// unpackCSVs writes the pack's <sub>/*.csv files into dest (flat) and
// returns how many it held and how many differed from dest's copies.
func unpackCSVs(pack, sub, dest string) (n, changed int, err error) {
	f, err := os.Open(pack)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, 0, err
	}
	tr := tar.NewReader(gz)
	for {
		hd, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return n, changed, nil
		}
		if err != nil {
			return n, changed, err
		}
		if hd.Typeflag != tar.TypeReg {
			continue
		}
		dir, name := filepath.Split(filepath.Clean(hd.Name))
		if filepath.Clean(dir) != sub || !strings.HasSuffix(name, ".csv") || strings.HasPrefix(name, ".") {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, 64<<20))
		if err != nil {
			return n, changed, err
		}
		n++
		path := filepath.Join(dest, name)
		if old, err := os.ReadFile(path); err == nil && string(old) == string(b) {
			continue
		}
		if err := os.WriteFile(path+".part", b, 0o644); err != nil {
			return n, changed, err
		}
		if err := os.Rename(path+".part", path); err != nil {
			return n, changed, err
		}
		changed++
	}
}
