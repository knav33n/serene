package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/market"
)

// hearthEnv is hearth's .env, which holds the key hearth's token store is
// sealed with (deploy/hearth/env.sh uploads it).
const hearthEnv = "deploy/hearth/server.env"

// hearthBrokers are the logins hearth trades with: serene's signals, live
// and manual orders.
var hearthBrokers = map[string]bool{"zerodha": true, "upstox": true, "fyers": true, "breeze": true}

// envValue reads one variable from a .env file without setting it.
func envValue(path, name string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if ok && strings.TrimSpace(k) == name {
			return strings.Trim(strings.TrimSpace(v), `"'`), nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("%s has no %s", path, name)
}

// putArgs is a login as `serene auth put` takes it: the token sealed with
// hearth's key, so the command (which Systems Manager keeps in its history)
// never carries it in the clear.
func putArgs(t auth.Token, hearthKey string) ([]string, error) {
	sealer, err := auth.NewSealer(hearthKey)
	if err != nil {
		return nil, fmt.Errorf("hearth's SERENE_TOKEN_KEY: %w", err)
	}
	sealed, err := sealer.Seal(t.Broker, t.AccessToken)
	if err != nil {
		return nil, err
	}
	return []string{t.Broker, t.UserID, t.IssuedAt.UTC().Format(time.RFC3339), t.ExpiresAt.UTC().Format(time.RFC3339),
		base64.StdEncoding.EncodeToString(sealed)}, nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func awsCLI(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "aws", args...)
	cmd.Env = os.Environ()
	if os.Getenv("AWS_PROFILE") == "" {
		cmd.Env = append(cmd.Env, "AWS_PROFILE=iac")
	}
	if os.Getenv("AWS_REGION") == "" {
		cmd.Env = append(cmd.Env, "AWS_REGION=ap-south-1")
	}
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("aws %s: %s", args[0], strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// pushHearth stores a login on hearth, through Systems Manager like
// deploy/hearth/deploy.sh: hearth's serene opens it with its own key, keeps
// it and writes it into hearth's project_calm.
func pushHearth(ctx context.Context, t auth.Token) error {
	key, err := envValue(hearthEnv, "SERENE_TOKEN_KEY")
	if err != nil {
		return err
	}
	args, err := putArgs(t, key)
	if err != nil {
		return err
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	script := "cd /home/serene/app && sudo -u serene ./serene auth put " + strings.Join(quoted, " ")
	_, err = hearthRun(ctx, "serene auth put "+t.Broker, script, 80*time.Second)
	return err
}

// hearthRun runs a shell script on hearth as root through Systems Manager,
// like deploy/hearth/deploy.sh, waiting up to wait, and returns its output.
func hearthRun(ctx context.Context, comment, script string, wait time.Duration) (string, error) {
	instance, err := awsCLI(ctx, "ec2", "describe-instances", "--filters", "Name=tag:Name,Values=hearth",
		"Name=instance-state-name,Values=running", "--query", "Reservations[].Instances[].InstanceId", "--output", "text")
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(instance, "i-") || strings.ContainsAny(instance, " \t\n") {
		return "", fmt.Errorf("hearth isn't running (found %q)", instance)
	}
	params, _ := json.Marshal(map[string][]string{"commands": {script}, "executionTimeout": {fmt.Sprint(int(wait.Seconds()))}})
	id, err := awsCLI(ctx, "ssm", "send-command", "--instance-ids", instance, "--document-name", "AWS-RunShellScript",
		"--comment", comment, "--parameters", string(params), "--query", "Command.CommandId", "--output", "text")
	if err != nil {
		return "", err
	}
	for end := time.Now().Add(wait + 30*time.Second); time.Now().Before(end); {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
		status, _ := awsCLI(ctx, "ssm", "get-command-invocation", "--command-id", id, "--instance-id", instance,
			"--query", "Status", "--output", "text")
		switch status {
		case "", "Pending", "InProgress", "Delayed":
			continue
		}
		out, _ := awsCLI(ctx, "ssm", "get-command-invocation", "--command-id", id, "--instance-id", instance,
			"--query", "StandardOutputContent", "--output", "text")
		if out != "" {
			out += "\n"
		}
		if status == "Success" {
			return out, nil
		}
		msg, _ := awsCLI(ctx, "ssm", "get-command-invocation", "--command-id", id, "--instance-id", instance,
			"--query", "StandardErrorContent", "--output", "text")
		return out, fmt.Errorf("on hearth: %s: %s", status, msg)
	}
	return "", fmt.Errorf("hearth didn't answer in %s", wait+30*time.Second)
}

// authPut is `serene auth put BROKER USER ISSUED EXPIRES SEALED` on hearth:
// it opens the sealed token with this machine's key and stores it.
func authPut(ctx context.Context, store auth.Store, args []string) error {
	if len(args) != 5 {
		return errors.New("usage: serene auth put BROKER USER ISSUED EXPIRES SEALED")
	}
	sealer, err := auth.NewSealer(os.Getenv("SERENE_TOKEN_KEY"))
	if err != nil {
		return err
	}
	sealed, err := base64.StdEncoding.DecodeString(args[4])
	if err != nil {
		return errors.New("the sealed token isn't base64")
	}
	tok, err := sealer.Open(args[0], sealed)
	if err != nil {
		return err
	}
	t := auth.Token{Broker: args[0], UserID: args[1], AccessToken: tok}
	if t.IssuedAt, err = time.Parse(time.RFC3339, args[2]); err != nil {
		return err
	}
	if t.ExpiresAt, err = time.Parse(time.RFC3339, args[3]); err != nil {
		return err
	}
	if !t.Valid(time.Now()) {
		return errors.New("that login has expired")
	}
	if err := store.Put(ctx, t); err != nil {
		return err
	}
	fmt.Printf("%s: stored %s's login until %s\n", t.Broker, t.UserID, t.ExpiresAt.Format(time.RFC3339))
	return nil
}

// hearthTokensSQL lists hearth's stored logins as authPut's five fields, tab
// separated. The token column is the ciphertext as stored, sealed with hearth's
// key, so Systems Manager's copy of the output holds no token in the clear.
const hearthTokensSQL = `SELECT broker, user_id,
	to_char(issued_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
	to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
	translate(encode(token_ciphertext, 'base64'), E'\n', '')
	FROM serene.broker_tokens ORDER BY broker`

// authPull is `serene auth pull [BROKER...]`: it copies hearth's logins into
// this machine's store. A new Fyers login starts the missing-data download, as
// one made here does.
func authPull(ctx context.Context, store auth.Store, names []string) error {
	for _, n := range names {
		if !hearthBrokers[n] {
			return fmt.Errorf("unknown broker %q", n)
		}
	}
	key, err := envValue(hearthEnv, "SERENE_TOKEN_KEY")
	if err != nil {
		return err
	}
	script := "cd /tmp && sudo -u serene psql -X -d serene -v ON_ERROR_STOP=1 -At -F \"$(printf '\\t')\" -c " + shellQuote(hearthTokensSQL)
	out, err := hearthRun(ctx, "serene auth pull", script, 60*time.Second)
	if err != nil {
		return err
	}
	pulled, err := storePulled(ctx, store, out, key, names, time.Now())
	if slices.Contains(pulled, "fyers") {
		err = errors.Join(err, fyersDataAfterLogin(printDelivery("fyers")))
	}
	return err
}

// storePulled stores the logins in hearthTokensSQL's output, only those named
// if any are. It passes over an expired login, and one no newer than the valid
// login already here. It returns the brokers whose login it stored.
func storePulled(ctx context.Context, store auth.Store, out, hearthKey string, names []string, now time.Time) ([]string, error) {
	sealer, err := auth.NewSealer(hearthKey)
	if err != nil {
		return nil, fmt.Errorf("hearth's SERENE_TOKEN_KEY: %w", err)
	}
	var pulled []string
	var errs []error
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 5 {
			return pulled, errors.New("hearth's list of logins isn't in the form expected")
		}
		if len(names) > 0 && !slices.Contains(names, f[0]) {
			continue
		}
		seen[f[0]] = true
		stored, err := storeOnePulled(ctx, store, sealer, f, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f[0], err))
		}
		if stored {
			pulled = append(pulled, f[0])
		}
	}
	for _, n := range names {
		if !seen[n] {
			errs = append(errs, fmt.Errorf("%s: hearth has no login", n))
		}
	}
	if len(seen) == 0 && len(names) == 0 {
		errs = append(errs, errors.New("hearth has no logins"))
	}
	return pulled, errors.Join(errs...)
}

// storeOnePulled reports whether it stored the login.
func storeOnePulled(ctx context.Context, store auth.Store, sealer *auth.Sealer, f []string, now time.Time) (bool, error) {
	t := auth.Token{Broker: f[0], UserID: f[1]}
	var err error
	if t.IssuedAt, err = time.Parse(time.RFC3339, f[2]); err != nil {
		return false, err
	}
	if t.ExpiresAt, err = time.Parse(time.RFC3339, f[3]); err != nil {
		return false, err
	}
	if !t.Valid(now) {
		return false, fmt.Errorf("hearth's login expired %s", t.ExpiresAt.In(market.IST).Format("Mon 2 Jan 15:04 IST"))
	}
	// An unreadable login here is no reason to keep it: the pull replaces it.
	// Issue times travel in whole seconds.
	if have, err := store.Get(ctx, t.Broker); err == nil && have.Valid(now) && !t.IssuedAt.After(have.IssuedAt.Truncate(time.Second)) {
		fmt.Printf("%s: the login here is as new as hearth's, kept\n", t.Broker)
		return false, nil
	}
	sealed, err := base64.StdEncoding.DecodeString(f[4])
	if err != nil {
		return false, errors.New("the sealed token isn't base64")
	}
	if t.AccessToken, err = sealer.Open(t.Broker, sealed); err != nil {
		return false, fmt.Errorf("opening it with the key in %s: %w", hearthEnv, err)
	}
	if err := store.Put(ctx, t); err != nil {
		return false, err
	}
	fmt.Printf("%s: pulled %s's login, good until %s\n", t.Broker, t.UserID, t.ExpiresAt.In(market.IST).Format("Mon 2 Jan 15:04 IST"))
	return true, nil
}

// afterLogin hands a new login on to hearth for the brokers it trades with
// (unless toHearth is false), reporting each place as it starts and as it ends.
func afterLogin(ctx context.Context, store auth.Store, broker string, toHearth bool, report func(auth.Delivery)) error {
	t, err := store.Get(ctx, broker)
	if err != nil {
		return err
	}
	var errs []error
	send := func(to string, fn func() error) {
		report(auth.Delivery{To: to, State: "sending"})
		if err := fn(); err != nil {
			report(auth.Delivery{To: to, State: "failed", Error: err.Error()})
			errs = append(errs, fmt.Errorf("%s: %w", to, err))
			return
		}
		report(auth.Delivery{To: to, State: "ok"})
	}
	if toHearth && hearthBrokers[broker] {
		send("hearth", func() error { return pushHearth(ctx, t) })
	}
	if broker == "fyers" {
		errs = append(errs, fyersDataAfterLogin(report))
	}
	return errors.Join(errs...)
}

// fyersDataAfterLogin starts the missing-data download on a new Fyers login,
// unless SERENE_NO_FYERS_SYNC is set.
func fyersDataAfterLogin(report func(auth.Delivery)) error {
	if os.Getenv("SERENE_NO_FYERS_SYNC") != "" {
		return nil
	}
	if err := startFyersSync(report); err != nil {
		return fmt.Errorf("fyers data: %w", err)
	}
	return nil
}

// printDelivery is a report for the terminal.
func printDelivery(broker string) func(auth.Delivery) {
	return func(d auth.Delivery) {
		switch d.State {
		case "ok":
			fmt.Printf("%s: sent to %s\n", broker, d.To)
		case "failed":
			fmt.Fprintf(os.Stderr, "%s: not sent to %s: %s\n", broker, d.To, d.Error)
		}
	}
}
