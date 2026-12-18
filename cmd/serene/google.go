package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/gsheet"
)

// New Google Sheets are made in a folder of the user's own Drive from this
// machine, then shared with the service account that fills them here and on
// hearth. The login reaches only that folder and files serene made, and is
// never copied to hearth.

const googleFolder = "1jww_xmPArGCLsMw3ynSwzaQge8uNVCY7" // the user's, 2026-12-17

func runGoogle(ctx context.Context, cmd string, args []string) error {
	fs := flag.NewFlagSet("google "+cmd, flag.ContinueOnError)
	clientFile := fs.String("client", "secrets/google-client.json", "the Desktop app OAuth client's file from Google Cloud")
	userFile := fs.String("user", "secrets/google-user.token", "where the login is kept")
	folder := fs.String("folder", googleFolder, "the Drive folder new sheets go into; picked in the browser at login")
	sheetKey := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_EMAIL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if cmd != "login" && cmd != "sheet" {
		return fmt.Errorf("unknown command %q: google login or sheet", cmd)
	}
	oc, err := gsheet.ReadOAuthClient(*clientFile)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no %s: make a Desktop app OAuth client in Google Cloud and save its JSON there (README, Google Sheets)", *clientFile)
	} else if err != nil {
		return err
	}
	if cmd == "login" {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		refresh, err := gsheet.Login(ctx, oc, *folder, func(address string) {
			fmt.Printf("Sign in to Google in the browser on this machine, and select the folder it shows:\n%s\n", address)
			openBrowser(address)
		})
		if err != nil {
			return err
		}
		d, err := gsheet.OpenDrive(ctx, oc, refresh, *folder)
		if err != nil {
			return err
		}
		in, err := d.Check(ctx)
		if err != nil {
			return err
		}
		if err := os.WriteFile(*userFile, []byte(refresh+"\n"), 0o600); err != nil {
			return err
		}
		fmt.Printf("Signed in; new sheets go into the Drive folder %q. The login is in %s. Next: serene google sheet \"NAME\"\n", in, *userFile)
		return nil
	}
	name := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if name == "" {
		return errors.New(`which sheet? serene google sheet "NAME"`)
	}
	if err := auth.LoadDotEnv(".env"); err != nil {
		return err
	}
	email := os.Getenv("GOOGLE_SHEETS_EMAIL")
	if email == "" {
		key, err := gsheet.ReadKey(*sheetKey)
		if err != nil {
			return err
		}
		email = key.Email
	}
	refresh, err := os.ReadFile(*userFile)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("not signed in to Google on this machine: run `serene google login`")
	} else if err != nil {
		return err
	}
	d, err := gsheet.OpenDrive(ctx, oc, strings.TrimSpace(string(refresh)), *folder)
	if err != nil {
		return fmt.Errorf("%w\nIf the login has expired or was revoked, run `serene google login` again", err)
	}
	id, made, err := d.Spreadsheet(ctx, name, email)
	if err != nil {
		return err
	}
	fmt.Printf("%s %q, shared with the service account:\nhttps://docs.google.com/spreadsheets/d/%s\n",
		map[bool]string{true: "Made", false: "Already there:"}[made], name, id)
	return nil
}
