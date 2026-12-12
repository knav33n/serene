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
func runScanPull(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("scan pull", flag.ContinueOnError)
	dest := fs.String("dest", "~/INSIGHTS/scans", "where the CSVs go")
	useSlack := fs.Bool("slack", false, "post a failure to SLACK_ALERT_CHANNEL (from .env)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	err := pullScans(ctx, expandHome(*dest))
	if err != nil && *useSlack {
		if lerr := auth.LoadDotEnv(".env"); lerr != nil || os.Getenv("SLACK_TOKEN") == "" {
			fmt.Fprintln(os.Stderr, "scan pull: no Slack:", lerr)
		} else {
			postAlert(ctx, slack.New(os.Getenv("SLACK_TOKEN")), os.Getenv("SLACK_CHANNEL"),
				fmt.Sprintf(":x: *scan pull failed:* %v\nThe CSVs stay on hearth for the next run. If AWS's login expired: `aws sso login --profile iac`, then `serene scan pull`.", err))
		}
	}
	return err
}

func pullScans(ctx context.Context, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	account, err := awsCLI(ctx, "sts", "get-caller-identity", "--query", "Account", "--output", "text")
	if err != nil {
		return err
	}
	run := time.Now().UTC().Format("20060102T150405Z")
	bucket, key := "serene-"+account, "scanpull/"+run+".tgz"
	putURL, err := presignPut(ctx, bucket, key, time.Hour)
	if err != nil {
		return err
	}
	script := "set -e; cd /home/serene/app; if [ ! -d data/scans ]; then echo 'no scans yet'; exit 0; fi; " +
		"t=$(mktemp); tar -czf $t -C data scans; curl -fsS --retry 3 -T $t " + shellQuote(putURL) + "; rm -f $t; echo packed"
	out, err := hearthRun(ctx, "serene scan pull "+run, script, 5*time.Minute)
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
	pack := filepath.Join(tmp, "scans.tgz")
	if _, err := awsCLI(ctx, "s3", "cp", "s3://"+bucket+"/"+key, pack, "--only-show-errors"); err != nil {
		return err
	}
	if _, err := awsCLI(ctx, "s3", "rm", "s3://"+bucket+"/"+key, "--only-show-errors"); err != nil {
		fmt.Fprintln(os.Stderr, "scan pull:", err)
	}
	n, changed, err := unpackScans(pack, dest)
	if err != nil {
		return err
	}
	fmt.Printf("%d scan CSV(s) on hearth, %d new or changed, in %s\n", n, changed, dest)
	return nil
}

// unpackScans writes the pack's scans/*.csv files into dest (flat) and
// returns how many it held and how many differed from dest's copies.
func unpackScans(pack, dest string) (n, changed int, err error) {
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
		if filepath.Clean(dir) != "scans" || !strings.HasSuffix(name, ".csv") || strings.HasPrefix(name, ".") {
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
