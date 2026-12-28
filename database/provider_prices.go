package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"time"
)

// Amounts are exact integers in 1/Scale of Unit per million tokens. Cards
// are immutable: historical attempts keep the version captured at reserve.
type ProviderPriceTier struct {
	Name             string `json:"name"`
	UpToInput        int64  `json:"up_to_input"`
	InputPerMillion  int64  `json:"input_per_million"`
	CachedPerMillion int64  `json:"cached_per_million"`
	OutputPerMillion int64  `json:"output_per_million"`
}
type ProviderPrice struct {
	Platform   string              `json:"platform"`
	Product    string              `json:"product"`
	Model      string              `json:"model"`
	Unit       string              `json:"unit"`
	Scale      int64               `json:"scale"`
	Version    int64               `json:"version"`
	Tiers      []ProviderPriceTier `json:"tiers"`
	ValidFrom  time.Time           `json:"valid_from"`
	ValidUntil time.Time           `json:"valid_until"`
	Source     string              `json:"source"`
	Verified   bool                `json:"verified"`
}

func (p ProviderPrice) VersionID() string {
	return "card-" + strconv.FormatInt(p.Version, 10)
}

func (p ProviderPrice) Valid() bool {
	if p.Scale < 1 || p.Scale > 1_000_000_000 || p.Model == "" || p.Source == "" || len(p.Source) > 96 || p.Version < 0 || p.Version > 1<<53-1 ||
		len(p.Tiers) < 1 || len(p.Tiers) > 32 || p.Platform == "" || p.Product == "" || !quotaUnit(p.Unit) || p.Unit == "pp" ||
		!quotaText(p.Platform, p.Product, p.Model, p.Source) || !p.ValidUntil.After(p.ValidFrom) || p.ValidFrom.UnixNano() <= 0 ||
		!quotaTime(quotaNanos(p.ValidFrom)).Equal(p.ValidFrom) || !quotaTime(quotaNanos(p.ValidUntil)).Equal(p.ValidUntil) {
		return false
	}
	var last int64
	seen := map[string]bool{}
	for i, t := range p.Tiers {
		if seen[t.Name] || t.Name == "" || len(t.Name) > 96 || !quotaText(t.Name) || t.UpToInput > 9_000_000_000_000_000 ||
			(i == len(p.Tiers)-1 && t.UpToInput != 0) || (i < len(p.Tiers)-1 && t.UpToInput <= last) {
			return false
		}
		for _, price := range []int64{t.InputPerMillion, t.CachedPerMillion, t.OutputPerMillion} {
			if price < 0 || price > 9_000_000_000_000_000 {
				return false
			}
		}
		seen[t.Name] = true
		last = t.UpToInput
	}
	return true
}

const providerPriceKey = `platform=$1 AND product=$2 AND model=$3 AND unit=$4`

// Lock each price series by incrementing a revision in the transaction.
// Drafts never become applicable even when their proposed interval matches.
func (db *DB) SaveProviderPrice(ctx context.Context, p ProviderPrice) (ProviderPrice, error) {
	if !p.Valid() || p.Version >= 1<<53-1 {
		return ProviderPrice{}, ErrProviderLabel
	}
	err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO provider_price_head(platform,product,model,unit,version) VALUES($1,$2,$3,$4,0) ON CONFLICT DO NOTHING`, p.Platform, p.Product, p.Model, p.Unit); err != nil {
			return err
		}
		if err := providerCAS(ctx, tx, `UPDATE provider_price_head SET version=version+1 WHERE `+providerPriceKey+` AND version=$5`, p.Platform, p.Product, p.Model, p.Unit, p.Version); err != nil {
			return err
		}
		if p.Verified {
			var overlap bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM provider_price_card WHERE `+providerPriceKey+` AND verified=TRUE AND valid_from<$5 AND valid_until>$6)`, p.Platform, p.Product, p.Model, p.Unit, quotaNanos(p.ValidUntil), quotaNanos(p.ValidFrom)).Scan(&overlap); err != nil {
				return err
			}
			if overlap {
				return ErrProviderConflict
			}
		}
		p.Version++
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO provider_price_card(platform,product,model,unit,version,valid_from,valid_until,verified,card)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, p.Platform, p.Product, p.Model, p.Unit, p.Version, quotaNanos(p.ValidFrom), quotaNanos(p.ValidUntil), p.Verified, string(raw)); err != nil {
			return err
		}
		return db.auditProvider(ctx, tx, "price", 0, 0, p.Version)
	})
	if err != nil {
		return ProviderPrice{}, err
	}
	return p, nil
}

func (db *DB) ProviderPrices(ctx context.Context, filter ProviderPrice, limit, offset int) ([]ProviderPrice, int, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT card,COUNT(*) OVER() FROM provider_price_card WHERE
 ($1='' OR platform=$1) AND ($2='' OR product=$2) AND ($3='' OR model=$3) AND ($4='' OR unit=$4)
 ORDER BY seq DESC LIMIT $5 OFFSET $6`, filter.Platform, filter.Product, filter.Model, filter.Unit, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var total int
	out := []ProviderPrice{}
	for rows.Next() {
		var p ProviderPrice
		var raw string
		if err := rows.Scan(&raw, &total); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, 0, err
		}
		out = append(out, p)
	}
	return out, total, rows.Err()
}

// Resolve only by the complete billing key and half-open interval. A caller
// computing a comparison can request the prior verified card as a baseline.
func (db *DB) VerifiedProviderPrice(ctx context.Context, key ProviderPrice, at time.Time, comparison bool) (ProviderPrice, error) {
	q := `SELECT card,version,valid_from,valid_until FROM provider_price_card WHERE ` + providerPriceKey + ` AND verified=TRUE AND valid_from<=$5`
	if !comparison {
		q += ` AND valid_until>$5`
	}
	var raw string
	var version, start, end int64
	err := db.conn.QueryRowContext(ctx, q+` ORDER BY valid_from DESC LIMIT 1`, key.Platform, key.Product, key.Model, key.Unit, quotaNanos(at)).Scan(&raw, &version, &start, &end)
	if err != nil {
		return ProviderPrice{}, err
	}
	var p ProviderPrice
	if json.Unmarshal([]byte(raw), &p) != nil || !p.Valid() || !p.Verified || version < 1 || p.Version != version ||
		quotaNanos(p.ValidFrom) != start || quotaNanos(p.ValidUntil) != end ||
		p.Platform != key.Platform || p.Product != key.Product || p.Model != key.Model || p.Unit != key.Unit || at.Before(p.ValidFrom) || !comparison && !at.Before(p.ValidUntil) {
		return ProviderPrice{}, ErrProviderConflict
	}
	return p, nil
}
