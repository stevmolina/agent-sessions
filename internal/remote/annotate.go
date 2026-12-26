package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/usuario/sessions/internal/brainmap"
	"github.com/usuario/sessions/internal/digest"
	"github.com/usuario/sessions/internal/store"
)

// Annotate sets the clean title, the card and the digest on every row. The
// rows hold cleaned turns, so the card carries nothing the turns did not. Call
// it once after reading the index and before verifying or pushing, so
// verification covers the card text and Pending sees the same digest as Push.
func Annotate(rows []store.ExportRow, machine string, brains *brainmap.Map) {
	for i := range rows {
		derive(&rows[i], machine, brainOf(brains, rows[i]))
	}
}

func derive(row *store.ExportRow, machine, brain string) {
	applyDigest(row, digest.Build(digestInput(*row, machine, brain)))
}

func digestInput(row store.ExportRow, machine, brain string) digest.Input {
	return digest.Input{
		Source: row.Source, Provider: row.Provider, Machine: machine, Brain: brain,
		CWD: deref(row.CWD), StartedAt: deref(row.StartedAt), UpdatedAt: deref(row.UpdatedAt),
		Title: row.Title, Turns: row.Turns,
	}
}

func applyDigest(row *store.ExportRow, res digest.Result) {
	row.Title, row.Card, row.Digest = res.Title, res.Card, res.Digest
}

// AnnotateCached builds a cache for this snapshot. On a hit it sets only the
// digest, leaving the original cleaned input available for materialization.
// Use the returned function before verifying or writing a cached row.
func AnnotateCached(ctx context.Context, rows []store.ExportRow, machine string, brains *brainmap.Map, previous map[string]string) (map[string]string, func(store.ExportRow) store.ExportRow, error) {
	next := make(map[string]string, len(rows))
	for i := range rows {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		row := &rows[i]
		input := digestInput(*row, machine, brainOf(brains, *row))
		cacheKey, err := digestCacheKey(input)
		if err != nil {
			return nil, nil, err
		}
		row.CardInputHash = cacheKey
		value, ok := next[cacheKey]
		if !ok {
			value = previous[cacheKey]
		}
		if validDigest(value) {
			row.Card, row.Digest = "", value
		} else {
			applyDigest(row, digest.Build(input))
		}
		next[cacheKey] = row.Digest
	}
	return next, func(row store.ExportRow) store.ExportRow {
		if row.Card == "" {
			derive(&row, machine, brainOf(brains, row))
		}
		return row
	}, nil
}

func digestCacheKey(input digest.Input) (string, error) {
	hash := sha256.New()
	// The version prefix and complete typed JSON input avoid ambiguous field
	// boundaries and invalidate cached values when derivation rules change.
	hash.Write([]byte(digest.Version + "\x00"))
	if err := json.NewEncoder(hash).Encode(input); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func validDigest(value string) bool {
	if len(value) != 16 {
		return false
	}
	for i := range value {
		if c := value[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
