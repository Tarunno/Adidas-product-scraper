package scraper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// MaxProducts caps discovery at 300 unique product URLs (spec).
const MaxProducts = 300

// Phase values for State.Phase.
const (
	PhaseIdle          = "idle"
	PhaseDiscovering   = "discovering"
	PhaseFetching      = "fetching"
	PhaseDone          = "done"
	PhaseCookieExpired = "cookie_expired"
	PhaseError         = "error"
)

// State is the persisted scrape checkpoint.
type State struct {
	Phase          string    `json:"phase"`
	DiscoveredURLs []string  `json:"discovered_urls"`
	NextIndex      int       `json:"next_index"`
	Parsed         int       `json:"parsed"`
	Failed         int       `json:"failed"`
	LastError      string    `json:"last_error"`
	Cookie         string    `json:"cookie"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Store is the persistence backend the runner needs.
type Store interface {
	SaveProduct(ctx context.Context, p *Product) error
	UpdateState(ctx context.Context, s State) error
	GetState(ctx context.Context) (State, error)
	ListProducts(ctx context.Context) ([]Product, error)
}

// Runner orchestrates discovery + fetching + parsing, pausing on WAF blocks
// and resuming from the checkpoint once a new cookie arrives.
type Runner struct {
	store   Store
	mu      sync.Mutex
	state   State
	running bool
	cancel  context.CancelFunc
}

func NewRunner(store Store) (*Runner, error) {
	st, err := store.GetState(context.Background())
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	if st.Phase == "" {
		st.Phase = PhaseIdle
	}
	// A run interrupted by a server restart is resumable, not cookie-blocked.
	if st.Phase == PhaseDiscovering || st.Phase == PhaseFetching {
		st.Phase = PhaseIdle
		st.LastError = "previous run interrupted by server restart; press Scrap to resume"
		_ = store.UpdateState(context.Background(), st)
	}
	return &Runner{store: store, state: st}, nil
}

// StateSnapshot returns the current state (thread-safe copy).
func (r *Runner) StateSnapshot() State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// IsRunning reports whether a scrape goroutine is active.
func (r *Runner) IsRunning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

// SetCookie stores a new cookie. If scraping was paused on a WAF block,
// it resumes automatically from the checkpoint.
func (r *Runner) SetCookie(cookie string) bool {
	r.mu.Lock()
	resume := r.state.Phase == PhaseCookieExpired
	r.state.Cookie = cookie
	r.state.UpdatedAt = time.Now().UTC()
	if resume {
		r.state.Phase = PhaseIdle
		r.state.LastError = ""
	}
	_ = r.store.UpdateState(context.Background(), r.state)
	running := r.running
	r.mu.Unlock()

	if resume && !running {
		go r.run()
		return true
	}
	return false
}

// Start begins (or resumes) a scrape. It reports whether a run was started.
func (r *Runner) Start() error {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return errors.New("scrape already running")
	}
	switch r.state.Phase {
	case PhaseCookieExpired:
		r.mu.Unlock()
		return errors.New("cookies expired — enter a new cookie first")
	case PhaseDiscovering, PhaseFetching:
		r.mu.Unlock()
		return errors.New("scrape already running")
	}
	// Done/error → fresh run. Idle keeps any existing checkpoint (resume).
	switch r.state.Phase {
	case PhaseDone, PhaseError:
		r.state.DiscoveredURLs = nil
		r.state.NextIndex = 0
		r.state.Parsed = 0
		r.state.Failed = 0
		r.state.LastError = ""
	}
	if r.state.Cookie == "" {
		r.mu.Unlock()
		return errors.New("no cookie set — paste browser cookies first")
	}
	r.state.Phase = PhaseDiscovering
	r.state.UpdatedAt = time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.running = true
	r.mu.Unlock()

	go r.runCtx(ctx)
	return nil
}

func (r *Runner) run() {
	r.mu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.running = true
	r.mu.Unlock()
	r.runCtx(ctx)
}

func (r *Runner) runCtx(ctx context.Context) {
	defer func() {
		r.mu.Lock()
		r.running = false
		if r.cancel != nil {
			r.cancel()
			r.cancel = nil
		}
		r.mu.Unlock()
	}()

	client := NewClient(r.StateSnapshot().Cookie)

	// Discovery (skipped when resuming with an existing URL list).
	r.mu.Lock()
	needDiscovery := len(r.state.DiscoveredURLs) == 0
	r.mu.Unlock()

	if needDiscovery {
		slog.Info("discovery started")
		urls, err := client.DiscoverProductURLs(MaxProducts)
		r.mu.Lock()
		if err != nil {
			r.pause(err, urls)
			r.mu.Unlock()
			return
		}
		r.state.DiscoveredURLs = urls
		r.state.NextIndex = 0
		r.state.Parsed = 0
		r.state.Failed = 0
		r.state.Phase = PhaseFetching
		r.state.UpdatedAt = time.Now().UTC()
		_ = r.store.UpdateState(context.Background(), r.state)
		slog.Info("discovery done", "urls", len(urls))
		r.mu.Unlock()
	} else {
		r.mu.Lock()
		r.state.Phase = PhaseFetching
		r.state.UpdatedAt = time.Now().UTC()
		_ = r.store.UpdateState(context.Background(), r.state)
		r.mu.Unlock()
	}

	// Fetch + parse loop, resuming from NextIndex.
	for {
		r.mu.Lock()
		i := r.state.NextIndex
		total := len(r.state.DiscoveredURLs)
		r.mu.Unlock()
		if i >= total {
			r.mu.Lock()
			r.state.Phase = PhaseDone
			r.state.UpdatedAt = time.Now().UTC()
			_ = r.store.UpdateState(context.Background(), r.state)
			slog.Info("scrape done", "parsed", r.state.Parsed, "failed", r.state.Failed)
			r.mu.Unlock()
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}

		url := r.state.DiscoveredURLs[i]
		body, err := client.Get(url)
		if err != nil {
			r.mu.Lock()
			if errors.Is(err, ErrCookieExpired) {
				// Stop, keep everything scraped so far, wait for a new cookie.
				r.state.Phase = PhaseCookieExpired
				r.state.LastError = err.Error()
				slog.Warn("WAF block — pausing for new cookie", "at", url, "index", i)
			} else {
				r.state.Failed++
				r.state.LastError = err.Error()
				slog.Error("fetch failed", "url", url, "err", err)
			}
			r.state.UpdatedAt = time.Now().UTC()
			_ = r.store.UpdateState(context.Background(), r.state)
			phase := r.state.Phase
			r.mu.Unlock()
			if phase == PhaseCookieExpired {
				return
			}
			continue
		}

		p, err := client.ParseProduct(url, body)
		if err != nil {
			r.mu.Lock()
			r.state.Failed++
			r.state.LastError = err.Error()
			r.state.UpdatedAt = time.Now().UTC()
			_ = r.store.UpdateState(context.Background(), r.state)
			r.mu.Unlock()
			slog.Error("parse failed", "url", url, "err", err)
			continue
		}
		if err := r.store.SaveProduct(context.Background(), p); err != nil {
			r.mu.Lock()
			r.state.Failed++
			r.state.LastError = err.Error()
			r.state.UpdatedAt = time.Now().UTC()
			_ = r.store.UpdateState(context.Background(), r.state)
			r.mu.Unlock()
			slog.Error("save failed", "url", url, "err", err)
			continue
		}

		r.mu.Lock()
		r.state.Parsed++
		r.state.NextIndex = i + 1
		r.state.LastError = ""
		r.state.UpdatedAt = time.Now().UTC()
		_ = r.store.UpdateState(context.Background(), r.state)
		r.mu.Unlock()
	}
}

// pause records a failed discovery: cookie block → cookie_expired, else error.
func (r *Runner) pause(err error, partialURLs []string) {
	if errors.Is(err, ErrCookieExpired) {
		r.state.Phase = PhaseCookieExpired
	} else {
		r.state.Phase = PhaseError
	}
	r.state.LastError = err.Error()
	if len(partialURLs) > 0 && len(r.state.DiscoveredURLs) == 0 {
		r.state.DiscoveredURLs = partialURLs
	}
	r.state.UpdatedAt = time.Now().UTC()
	_ = r.store.UpdateState(context.Background(), r.state)
	slog.Error("discovery stopped", "phase", r.state.Phase, "err", err)
}