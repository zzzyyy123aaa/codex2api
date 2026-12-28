// Command quota_bind is an offline operator tool. It accepts one mapping on
// stdin, never OAuth material, and cannot change scheduling or billing.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/config"
	"github.com/codex2api/database"
)

type mapping struct {
	AttemptID      string    `json:"attempt_id"`
	AccountID      int64     `json:"account_id"`
	RegistrationID string    `json:"registration_id"`
	Expected       *int64    `json:"expected_version"`
	Workspace      string    `json:"workspace"`
	Subscription   string    `json:"subscription_id"`
	Plan           string    `json:"plan"`
	Application    string    `json:"application"`
	Windows        []string  `json:"windows"`
	Until          time.Time `json:"valid_until"`
}

var invalid = errors.New("缺少已核实的映射信息或来源不匹配")

func readMapping(in io.Reader) (mapping, error) {
	var m mapping
	raw, err := io.ReadAll(io.LimitReader(in, 8193))
	if err != nil || len(raw) > 8192 {
		return m, invalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&m) != nil || dec.Decode(new(any)) != io.EOF || m.Expected == nil || *m.Expected < 0 ||
		m.AttemptID == "" || m.Workspace == "" || m.Subscription == "" || m.Windows == nil ||
		m.AccountID < 0 || (m.AccountID > 0) == (m.RegistrationID != "") {
		return m, invalid
	}
	return m, nil
}

func bind(ctx context.Context, db *database.DB, m mapping) error {
	a, _, err := db.QuotaAttemptByID(ctx, m.AttemptID)
	if err != nil || a.Ref.Platform != "codex" || a.Ref.AccountID != m.AccountID || a.Ref.RegistrationID != m.RegistrationID ||
		(a.Ref.Source != "legacy" && a.Ref.Source != "personal") {
		return invalid
	}
	// Keep binding history forward-only. The evidence selects an immutable
	// reference, never the past date of that particular request.
	o := auth.NewQuotaObserver(db, auth.QuotaOptions{})
	defer o.Close()
	return o.BindSubject(ctx, a.Ref, auth.QuotaEvidence{Basis: "admin", SubscriptionID: m.Subscription,
		Workspace: m.Workspace, Plan: m.Plan, Application: m.Application, Windows: m.Windows, ValidUntil: m.Until}, *m.Expected)
}

func run() error {
	cfg, err := config.Load(".env")
	if err != nil || os.Getenv("CODEX_QUOTA_OBSERVATION") != "observe" {
		return errors.New("请检查业务数据库配置并显式启用 observe")
	}
	m, err := readMapping(os.Stdin)
	if err != nil {
		return err
	}
	db, err := database.New(cfg.Database.Driver, cfg.Database.DSN(), cfg.Database.Schema)
	if err != nil {
		return errors.New("无法打开业务数据库")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := bind(ctx, db, m); err != nil {
		if errors.Is(err, database.ErrQuotaConflict) {
			return errors.New("版本已变化，请重新核对当前映射")
		}
		return errors.New("映射未写入，请核实来源、工作区、有效期和数据库状态")
	}
	fmt.Printf("影子映射已写入，版本 %d\n", *m.Expected+1)
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
