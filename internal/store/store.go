// Package store persists scraped products and the scrape checkpoint in
// Postgres. Products are stored as one JSONB record (plus a few flat
// columns for querying); the checkpoint is a singleton row.
package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"adidas-crawler/internal/scraper"
)

const schema = `
CREATE TABLE IF NOT EXISTS products (
	id          SERIAL PRIMARY KEY,
	product_url TEXT UNIQUE NOT NULL,
	product_number TEXT NOT NULL DEFAULT '',
	product_name     TEXT NOT NULL DEFAULT '',
	overall_rating DOUBLE PRECISION NOT NULL DEFAULT 0,
	review_count INT NOT NULL DEFAULT 0,
	data        JSONB NOT NULL,
	scraped_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS scrape_state (
	id              INT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
	phase           TEXT NOT NULL DEFAULT 'idle',
	discovered_urls JSONB NOT NULL DEFAULT '[]'::jsonb,
	next_index      INT NOT NULL DEFAULT 0,
	parsed          INT NOT NULL DEFAULT 0,
	failed          INT NOT NULL DEFAULT 0,
	last_error      TEXT NOT NULL DEFAULT '',
	cookie          TEXT NOT NULL DEFAULT '',
	updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);`

type Store struct {
	pool *pgxpool.Pool
}

// New connects to Postgres (with retries) and applies the schema.
func New(ctx context.Context, url string) (*Store, error) {
	var pool *pgxpool.Pool
	var err error
	for attempt := 1; attempt <= 15; attempt++ {
		pool, err = pgxpool.New(ctx, url)
		if err == nil {
			err = pool.Ping(ctx)
		}
		if err == nil {
			break
		}
		if pool != nil {
			pool.Close()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	s := &Store{pool: pool}
	if _, err := s.pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() { s.pool.Close() }

// SaveProduct upserts one product record.
func (s *Store) SaveProduct(ctx context.Context, p *scraper.Product) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO products (product_url, product_number, product_name, overall_rating, review_count, data, scraped_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (product_url) DO UPDATE SET
			product_number = EXCLUDED.product_number,
			product_name   = EXCLUDED.product_name,
			overall_rating = EXCLUDED.overall_rating,
			review_count   = EXCLUDED.review_count,
			data           = EXCLUDED.data,
			scraped_at     = EXCLUDED.scraped_at`,
		p.ProductURL, p.ProductNumber, p.ProductName, p.OverallRating, p.ReviewCount, data, p.ScrapedAt)
	return err
}

// ListProducts returns all stored products, oldest first.
func (s *Store) ListProducts(ctx context.Context) ([]scraper.Product, error) {
	rows, err := s.pool.Query(ctx, `SELECT data FROM products ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scraper.Product
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var p scraper.Product
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetState loads the checkpoint singleton row.
func (s *Store) GetState(ctx context.Context) (scraper.State, error) {
	var st scraper.State
	var urls []byte
	err := s.pool.QueryRow(ctx, `
		SELECT phase, discovered_urls, next_index, parsed, failed, last_error, cookie, updated_at
		FROM scrape_state WHERE id = 1`).
		Scan(&st.Phase, &urls, &st.NextIndex, &st.Parsed, &st.Failed, &st.LastError, &st.Cookie, &st.UpdatedAt)
	if err != nil {
		// No row yet → fresh idle state.
		return scraper.State{Phase: scraper.PhaseIdle}, nil
	}
	if len(urls) > 0 {
		_ = json.Unmarshal(urls, &st.DiscoveredURLs)
	}
	return st, nil
}

// UpdateState upserts the checkpoint singleton row.
func (s *Store) UpdateState(ctx context.Context, st scraper.State) error {
	urls, err := json.Marshal(st.DiscoveredURLs)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO scrape_state (id, phase, discovered_urls, next_index, parsed, failed, last_error, cookie, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, $7, now())
		ON CONFLICT (id) DO UPDATE SET
			phase           = EXCLUDED.phase,
			discovered_urls = EXCLUDED.discovered_urls,
			next_index      = EXCLUDED.next_index,
			parsed          = EXCLUDED.parsed,
			failed          = EXCLUDED.failed,
			last_error      = EXCLUDED.last_error,
			cookie          = EXCLUDED.cookie,
			updated_at      = now()`,
		st.Phase, urls, st.NextIndex, st.Parsed, st.Failed, st.LastError, st.Cookie)
	return err
}