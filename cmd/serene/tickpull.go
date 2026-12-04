package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/market"
	"serene/internal/slack"
)

// Moving expired tick recordings off hearth (user, 2026-12-04: "tick
// recordings should be downloaded when the contract expires and stored in
// ~/INSIGHTS and deleted in prod after the move"): a local timer runs
// `serene ticks pull` at 16:00 IST on weekdays, after the recorder stops at
// 15:31. Through Systems Manager, hearth's `serene ticks expired` packs every
// file whose contract has expired (NIFTY on its Tuesday expiry, SENSEX on
// Thursday, BANKNIFTY on its monthly one; holiday-moved expiries follow the
// day files) and uploads the pack to S3 with a URL presigned here (hearth's
// role can't PutObject); this machine unpacks it into ~/INSIGHTS/ticks/<day>/
// and checks every size, and only then does hearth delete those files. A
// failed run leaves everything on hearth for the next one.

// tickMoveGrace is how long after the recorder's 15:31 stop an expiry day's
// files count as finished.
const tickMoveGrace = 4 * time.Minute

// tickEntry is a file in a move: its path under the ticks dir and size.
// Keep marks a copy that stays on hearth (the day's contract files).
type tickEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Keep bool   `json:"keep,omitempty"`
	src  string
}

// tickDayFile is an index's day file for a day and that index's name.
type tickDayFile struct{ index, path string }

// tickFileExpiries maps d's tick file names of recorded options to their
// expiry, from d's day files, and gives the expiry the day's other files
// (the NIFTY 50 index, the NIFTY future, anything else) move with: NIFTY's,
// else the earliest recorded, else d itself.
func tickFileExpiries(paperDir string, d market.Date) (map[string]market.Date, market.Date, []tickDayFile, error) {
	byFile := map[string]market.Date{}
	var nifty, earliest market.Date
	var dayFiles []tickDayFile
	for _, x := range tickIndices {
		path := tickDayPath(paperDir, x, d)
		var st tickDayState
		ok, err := readJSONFile(path, &st)
		if err != nil {
			return nil, market.Date{}, nil, fmt.Errorf("%s: %w", path, err)
		}
		if !ok || st.Expiry.IsZero() {
			continue
		}
		dayFiles = append(dayFiles, tickDayFile{x.Name, path})
		for _, l := range st.Legs {
			byFile[filepath.Base(tickPath("", d, string(x.Exchange)+":"+l.Symbol))] = st.Expiry
		}
		if x.Name == "NIFTY" {
			nifty = st.Expiry
		}
		if earliest.IsZero() || st.Expiry.Before(earliest) {
			earliest = st.Expiry
		}
	}
	other := nifty
	if other.IsZero() {
		other = earliest
	}
	if other.IsZero() {
		other = d
	}
	return byFile, other, dayFiles, nil
}

// tickExpired reports whether files of a contract expiring on e are finished at now.
func tickExpired(e market.Date, now time.Time) bool {
	today := market.DateOf(now)
	if e.Before(today) {
		return true
	}
	return e == today && now.In(market.IST).Sub(today.At(0, 0)) >= time.Duration(tickEnd)*time.Minute+tickMoveGrace
}

// expiredTickFiles lists the files under dir (<day>/...) whose contracts
// have expired by now, plus copies of those days' contract files.
func expiredTickFiles(dir, paperDir string, now time.Time) ([]tickEntry, error) {
	days, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []tickEntry
	for _, de := range days {
		d, err := market.ParseDate(de.Name())
		if !de.IsDir() || err != nil {
			continue
		}
		byFile, other, dayFiles, err := tickFileExpiries(paperDir, d)
		if err != nil {
			return nil, err
		}
		n := len(out)
		root := filepath.Join(dir, de.Name())
		err = filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
			if err != nil || !e.Type().IsRegular() {
				return err
			}
			exp, ok := byFile[e.Name()]
			if !ok || filepath.Dir(path) != root {
				exp = other
			}
			if !tickExpired(exp, now) {
				return nil
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(dir, path)
			out = append(out, tickEntry{Path: filepath.ToSlash(rel), Size: fi.Size(), src: path})
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(out) == n {
			continue
		}
		for _, df := range dayFiles {
			fi, err := os.Stat(df.path)
			if err != nil {
				return nil, err
			}
			out = append(out, tickEntry{Path: de.Name() + "/contracts-" + df.index + ".json", Size: fi.Size(), Keep: true, src: df.path})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

const (
	tickPackName     = "ticks.tgz"
	tickManifestName = "MANIFEST.json"
)

// runTicksExpired is `serene ticks expired` on hearth. Without flags it lists;
// --stage DIR packs the files into DIR/ticks.tgz (with MANIFEST.json); --stage
// DIR --delete SHA256 deletes the staged manifest's files once the pack's hash
// matches what the puller received, then the stage.
func runTicksExpired(_ context.Context, args []string) error {
	fs := flag.NewFlagSet("ticks expired", flag.ContinueOnError)
	dir := fs.String("dir", "data/ticks", "the recorder's tick files")
	paperDir := fs.String("paper", "data/paper", "the recorder's day files")
	stage := fs.String("stage", "", "pack the expired files into this new folder")
	del := fs.String("delete", "", "with --stage: the pack's SHA-256 as received; delete its files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *del != "" {
		if *stage == "" {
			return errors.New("--delete needs --stage")
		}
		return deleteStagedTicks(*dir, *stage, *del)
	}
	es, err := expiredTickFiles(*dir, *paperDir, time.Now())
	if err != nil {
		return err
	}
	var size int64
	moved := 0
	for _, e := range es {
		if !e.Keep {
			moved++
			size += e.Size
		}
	}
	if *stage == "" {
		for _, e := range es {
			fmt.Printf("%12d %s\n", e.Size, e.Path)
		}
	}
	if moved == 0 {
		fmt.Println("nothing expired")
		return nil
	}
	if *stage != "" {
		// Older stages are failed runs: their files are still in dir.
		if err := os.RemoveAll(filepath.Dir(*stage)); err != nil {
			return err
		}
		if err := os.MkdirAll(*stage, 0o755); err != nil {
			return err
		}
		sum, err := packTicks(filepath.Join(*stage, tickPackName), es)
		if err != nil {
			return err
		}
		fmt.Printf("packed sha256 %s\n", sum)
	}
	fmt.Printf("%d expired file(s), %.1f MB\n", moved, float64(size)/1e6)
	return nil
}

// packTicks writes the entries and their manifest to a gzipped tar and
// returns its SHA-256.
func packTicks(path string, es []tickEntry) (string, error) {
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	gz := gzip.NewWriter(io.MultiWriter(f, h))
	tw := tar.NewWriter(gz)
	man, _ := json.MarshalIndent(es, "", " ")
	if err := tw.WriteHeader(&tar.Header{Name: tickManifestName, Mode: 0o644, Size: int64(len(man)), ModTime: time.Now()}); err != nil {
		return "", err
	}
	if _, err := tw.Write(man); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), tickManifestName), man, 0o644); err != nil {
		return "", err
	}
	for _, e := range es {
		if err := addTarFile(tw, e); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func addTarFile(tw *tar.Writer, e tickEntry) error {
	f, err := os.Open(e.src)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() != e.Size {
		return fmt.Errorf("%s changed while packing", e.src)
	}
	if err := tw.WriteHeader(&tar.Header{Name: e.Path, Mode: 0o644, Size: e.Size, ModTime: fi.ModTime()}); err != nil {
		return err
	}
	_, err = io.CopyN(tw, f, e.Size)
	return err
}

// deleteStagedTicks removes the staged manifest's moved files from dir, and
// then day folders left empty, if the pack's hash is sum.
func deleteStagedTicks(dir, stage, sum string) error {
	f, err := os.Open(filepath.Join(stage, tickPackName))
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	f.Close()
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf("staged pack is %s, the puller got %s: nothing deleted", got, sum)
	}
	b, err := os.ReadFile(filepath.Join(stage, tickManifestName))
	if err != nil {
		return err
	}
	var es []tickEntry
	if err := json.Unmarshal(b, &es); err != nil {
		return err
	}
	n := 0
	dirs := map[string]bool{}
	for _, e := range es {
		if e.Keep {
			continue
		}
		path := filepath.Join(dir, filepath.FromSlash(e.Path))
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		if fi.Size() != e.Size {
			return fmt.Errorf("%s grew since it was packed: not deleted", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		n++
		for p := filepath.Dir(path); p != filepath.Clean(dir) && p != "."; p = filepath.Dir(p) {
			dirs[p] = true
		}
	}
	// Deepest first, so a trades/ folder goes before its day.
	ds := make([]string, 0, len(dirs))
	for p := range dirs {
		ds = append(ds, p)
	}
	sort.Slice(ds, func(i, j int) bool { return len(ds[i]) > len(ds[j]) })
	for _, p := range ds {
		os.Remove(p) // only if empty
	}
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	fmt.Printf("deleted %d file(s)\n", n)
	return nil
}

// runTicksPull is `serene ticks pull`, run here, not on hearth.
func runTicksPull(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ticks pull", flag.ContinueOnError)
	dest := fs.String("dest", "~/INSIGHTS/ticks", "where the tick files go, by day")
	dryRun := fs.Bool("dry-run", false, "list what hearth would hand over, move nothing")
	useSlack := fs.Bool("slack", false, "post a failure to SLACK_ALERT_CHANNEL (from .env)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	err := pullTicks(ctx, expandHome(*dest), *dryRun)
	if err != nil && *useSlack {
		if lerr := auth.LoadDotEnv(".env"); lerr != nil || os.Getenv("SLACK_TOKEN") == "" {
			fmt.Fprintln(os.Stderr, "ticks pull: no Slack:", lerr)
		} else {
			postAlert(ctx, slack.New(os.Getenv("SLACK_TOKEN")), os.Getenv("SLACK_CHANNEL"),
				fmt.Sprintf(":x: *ticks pull failed:* %v\nThe files stay on hearth for the next run. If AWS's login expired: `aws sso login --profile iac`, then `serene ticks pull`.", err))
		}
	}
	return err
}

func pullTicks(ctx context.Context, dest string, dryRun bool) error {
	const app = "cd /home/serene/app && sudo -u serene ./serene ticks expired"
	if dryRun {
		out, err := hearthRun(ctx, "serene ticks expired", app, time.Minute)
		fmt.Print(out)
		return err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	account, err := awsCLI(ctx, "sts", "get-caller-identity", "--query", "Account", "--output", "text")
	if err != nil {
		return err
	}
	run := time.Now().UTC().Format("20060102T150405Z")
	bucket, key := "serene-"+account, "tickpull/"+run+".tgz"
	putURL, err := presignPut(ctx, bucket, key, time.Hour)
	if err != nil {
		return err
	}
	stage := "data/ticks-out/" + run
	script := "set -e; " + app + " --stage " + stage + "; cd /home/serene/app; " +
		"if [ -f " + stage + "/" + tickPackName + " ]; then curl -fsS --retry 3 -T " + stage + "/" + tickPackName + " " + shellQuote(putURL) + "; fi"
	out, err := hearthRun(ctx, "serene ticks pull "+run, script, 15*time.Minute)
	fmt.Print(out)
	if err != nil {
		return err
	}
	sum := ""
	for _, l := range strings.Split(out, "\n") {
		if s, ok := strings.CutPrefix(strings.TrimSpace(l), "packed sha256 "); ok {
			sum = s
		}
	}
	if sum == "" {
		return nil // nothing expired
	}
	tmp, err := os.MkdirTemp(dest, ".incoming-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	pack := filepath.Join(tmp, tickPackName)
	if _, err := awsCLI(ctx, "s3", "cp", "s3://"+bucket+"/"+key, pack, "--only-show-errors"); err != nil {
		return err
	}
	if _, err := awsCLI(ctx, "s3", "rm", "s3://"+bucket+"/"+key, "--only-show-errors"); err != nil {
		fmt.Fprintln(os.Stderr, "ticks pull:", err)
	}
	got, n, err := unpackTicks(pack, dest)
	if err != nil {
		return err
	}
	if got != sum {
		return fmt.Errorf("pack is %s, hearth sent %s: kept on hearth", got, sum)
	}
	fmt.Printf("stored %d file(s) in %s\n", n, dest)
	out, err = hearthRun(ctx, "serene ticks expired --delete "+run, app+" --stage "+stage+" --delete "+sum, 2*time.Minute)
	fmt.Print(out)
	return err
}

// unpackTicks writes the pack's files under dest, checking each against its
// manifest, and returns the pack's SHA-256 and the number of files written.
func unpackTicks(pack, dest string) (string, int, error) {
	f, err := os.Open(pack)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	gz, err := gzip.NewReader(io.TeeReader(f, h))
	if err != nil {
		return "", 0, err
	}
	tr := tar.NewReader(gz)
	var want map[string]int64
	n := 0
	for {
		hd, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", 0, err
		}
		if hd.Name == tickManifestName {
			var es []tickEntry
			if err := json.NewDecoder(tr).Decode(&es); err != nil {
				return "", 0, err
			}
			want = map[string]int64{}
			for _, e := range es {
				want[e.Path] = e.Size
			}
			continue
		}
		size, ok := want[hd.Name]
		clean := filepath.Clean(filepath.FromSlash(hd.Name))
		if want == nil || !ok || hd.Typeflag != tar.TypeReg || hd.Size != size || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
			return "", 0, fmt.Errorf("unexpected %q in the pack", hd.Name)
		}
		path := filepath.Join(dest, clean)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", 0, err
		}
		tmp := path + ".part"
		w, err := os.Create(tmp)
		if err != nil {
			return "", 0, err
		}
		_, err = io.CopyN(w, tr, size)
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp, path)
		}
		if err != nil {
			os.Remove(tmp)
			return "", 0, err
		}
		delete(want, hd.Name)
		n++
	}
	if len(want) > 0 {
		return "", 0, fmt.Errorf("%d file(s) of the manifest missing from the pack", len(want))
	}
	if _, err := io.Copy(io.Discard, f); err != nil { // the rest, for the hash
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// presignPut is a SigV4 query-signed PUT URL for s3://bucket/key, from the
// AWS CLI's credentials (SSO included).
func presignPut(ctx context.Context, bucket, key string, ttl time.Duration) (string, error) {
	out, err := awsCLI(ctx, "configure", "export-credentials", "--format", "process")
	if err != nil {
		return "", err
	}
	var c struct{ AccessKeyId, SecretAccessKey, SessionToken string }
	if err := json.Unmarshal([]byte(out), &c); err != nil {
		return "", err
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "ap-south-1"
	}
	return presignS3Put(c.AccessKeyId, c.SecretAccessKey, c.SessionToken, region, bucket, key, time.Now(), ttl), nil
}

func presignS3Put(akid, secret, token, region, bucket, key string, now time.Time, ttl time.Duration) string {
	now = now.UTC()
	date, stamp := now.Format("20060102"), now.Format("20060102T150405Z")
	host := bucket + ".s3." + region + ".amazonaws.com"
	scope := date + "/" + region + "/s3/aws4_request"
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = awsEscape(s)
	}
	uri := "/" + strings.Join(segs, "/")
	q := map[string]string{
		"X-Amz-Algorithm":     "AWS4-HMAC-SHA256",
		"X-Amz-Credential":    akid + "/" + scope,
		"X-Amz-Date":          stamp,
		"X-Amz-Expires":       fmt.Sprint(int(ttl.Seconds())),
		"X-Amz-SignedHeaders": "host",
	}
	if token != "" {
		q["X-Amz-Security-Token"] = token
	}
	names := make([]string, 0, len(q))
	for k := range q {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, k := range names {
		parts[i] = awsEscape(k) + "=" + awsEscape(q[k])
	}
	query := strings.Join(parts, "&")
	canon := "PUT\n" + uri + "\n" + query + "\nhost:" + host + "\n\nhost\nUNSIGNED-PAYLOAD"
	ch := sha256.Sum256([]byte(canon))
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(ch[:])
	mac := func(k []byte, s string) []byte { m := hmac.New(sha256.New, k); m.Write([]byte(s)); return m.Sum(nil) }
	k := mac([]byte("AWS4"+secret), date)
	k = mac(k, region)
	k = mac(k, "s3")
	k = mac(k, "aws4_request")
	return "https://" + host + uri + "?" + query + "&X-Amz-Signature=" + hex.EncodeToString(mac(k, toSign))
}

// awsEscape is SigV4's URI encoding: everything but A–Z a–z 0–9 - _ . ~.
func awsEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}
