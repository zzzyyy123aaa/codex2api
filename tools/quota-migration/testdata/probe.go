// Built twice against the baseline and current modules. Never start a server.
package main

import (
	"context"
	"io"
	"log"
	"os"
	"regexp"
	"time"

	"github.com/codex2api/database"
)

var checkPolicy = func(context.Context, *database.DB, string) bool { return true }

func main() {
	log.SetOutput(io.Discard)
	if len(os.Args) != 4 || !probe(os.Args[1], os.Args[2], os.Args[3]) {
		os.Exit(1)
	}
}

func probe(driver, name, phase string) bool {
	if !regexp.MustCompile("^f6_[a-z0-9_]+$").MatchString(name) {
		return false
	}
	dsn := name + ".db"
	switch driver {
	case "postgres":
		dsn = "host=127.0.0.1 dbname=" + name + " sslmode=disable"
	case "sqlite":
	default:
		return false
	}
	db, err := database.New(driver, dsn)
	if err != nil {
		return false
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if !db.DrainBackgroundTasks(time.Minute) {
		return false
	}
	if phase == "seed" {
		if err = db.UpdateSystemSettings(ctx, &database.SystemSettings{SchedulerMode: "fill_first", MaxConcurrency: 7, MaxRetries: 1}); err != nil {
			return false
		}
		id, err := db.InsertAccount(ctx, "fixture", "inert-fixture", "")
		if err != nil || id != 1 {
			return false
		}
	}
	row, err := db.GetAccountByID(ctx, 1)
	if err != nil || row == nil || row.Name != "fixture" || row.GetCredential("refresh_token") != "inert-fixture" {
		return false
	}
	settings, err := db.GetSystemSettings(ctx)
	wantMode := "fill_first"
	if phase == "rollback" {
		wantMode = "quota_paced"
	}
	return err == nil && settings != nil && settings.SchedulerMode == wantMode && settings.MaxConcurrency == 7 && settings.MaxRetries == 1 && checkPolicy(ctx, db, phase)
}
