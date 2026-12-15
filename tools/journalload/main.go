// Command journalload posts random journals to the ledger at a steady rate,
// to see the ledger, its metrics and its dashboard under load.
//
//	go run ./tools/journalload -rate 5 -duration 1m
//
// It opens accounts with the account service, funds each from the GBP
// funding account, then posts random transfers between them. Some resend an
// earlier request with the same idempotency key (a retry, which moves
// nothing), and as balances drift some are refused for insufficient funds,
// so every outcome on the dashboard gets traffic. It prints a summary at the
// end.
//
// -hot makes one account take part in every journal, to measure how the
// ledger copes with an account that's always busy (each post locks the
// accounts it touches, so posts to one account queue behind each other):
//
//	-hot into      every transfer goes into the first account, like payments
//	               to a big merchant (give the senders enough: -fund)
//	-hot deposits  every journal is a deposit from the GBP funding account
//
// -shards N, with -hot into, first splits the first account into N shards
// (the ledger's POST /accounts/:id/shards), so payments into it run side by
// side instead of queueing for one row.
//
// It talks to the services the way any caller does, over HTTP and JSON, so
// it needs them running: `make dev` forwards the account service to
// localhost:8081 and the ledger to localhost:8082.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// maxRate is the most journals a second it will try. A ticker much faster
	// than this mostly spins, using a CPU core that the services under test
	// need, and at 1e9 a second the tick interval rounds to zero.
	maxRate = 50_000
	// retryPoolSize is how many recently posted journals retries pick from,
	// and latencySamples how many latencies the percentiles are worked out
	// from. Both are fixed, so memory stays flat however long the run.
	retryPoolSize  = 1000
	latencySamples = 100_000
)

// requestTimeout bounds every request, during setup and the run, so a
// service that accepts a request and never answers can't stall the tool. A
// variable only so tests can shorten it.
var requestTimeout = 10 * time.Second

// gbpFunding is the ledger's GBP funding account, where money from outside
// the bank comes from (funding.Account in pkg/funding).
const gbpFunding = "00000000-0000-4000-8000-000000000826"

type config struct {
	rate        float64       // journals per second
	duration    time.Duration // how long to keep posting
	accounts    int           // accounts to open and move money between
	fund        int64         // pence deposited into each account first
	maxAmount   int64         // the largest transfer, in pence
	retryShare  float64       // share of requests that resend an earlier one
	maxInFlight int           // requests allowed at once; more are skipped
	hot         string        // "" (spread), hotInto or hotDeposits
	shards      int           // with hotInto, split the first account into this many first (0: don't)
	accountURL  string
	ledgerURL   string
}

func main() {
	cfg := config{}
	flag.Float64Var(&cfg.rate, "rate", 5, "journals to post per second")
	flag.DurationVar(&cfg.duration, "duration", time.Minute, "how long to keep posting, like 30s or 5m")
	flag.IntVar(&cfg.accounts, "accounts", 10, "accounts to open and move money between")
	flag.Int64Var(&cfg.fund, "fund", 20_000, "pence to deposit into each account first (20000 is £200: low enough that some transfers are refused)")
	flag.Int64Var(&cfg.maxAmount, "max-amount", 10_000, "the largest transfer, in pence (10000 is £100)")
	flag.Float64Var(&cfg.retryShare, "retries", 0.1, "share of requests that resend an earlier one, from 0 to 1")
	flag.IntVar(&cfg.maxInFlight, "max-in-flight", 100, "requests allowed at once; more are counted as skipped")
	flag.IntVar(&cfg.shards, "shards", 0, "with -hot into, first split the account that receives every transfer into this many shards (at least 2; the ledger sets the most)")
	flag.StringVar(&cfg.hot, "hot", "", `make one account take part in every journal: "into" (every transfer into the first account) or "deposits" (every journal a deposit from the funding account)`)
	flag.StringVar(&cfg.accountURL, "account-url", "http://localhost:8081", "the account service")
	flag.StringVar(&cfg.ledgerURL, "ledger-url", "http://localhost:8082", "the ledger")
	flag.Parse()

	// Ctrl-C stops early and still prints the summary.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, newClient(cfg.maxInFlight), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "journalload:", err)
		os.Exit(1)
	}
}

// newClient returns an HTTP client with a pool of connections as big as the
// requests allowed at once, all kept open for reuse. Go's default client
// keeps only 2 idle per host, so at hundreds of requests in flight it dials
// and closes thousands of connections, until the machine runs out of local
// ports ("resource temporarily unavailable") and the tool measures that
// instead of the ledger.
func newClient(maxInFlight int) *http.Client {
	return &http.Client{Transport: &http.Transport{
		MaxConnsPerHost:     maxInFlight + 1, // one more for setup's account service calls
		MaxIdleConnsPerHost: maxInFlight + 1,
		IdleConnTimeout:     90 * time.Second,
	}}
}

func (c config) validate() error {
	switch {
	case math.IsNaN(c.rate) || math.IsInf(c.rate, 0) || c.rate <= 0:
		return errors.New("-rate must be a number more than 0")
	case c.rate > maxRate:
		return fmt.Errorf("-rate must be at most %d a second: a faster ticker mostly spins, using CPU the services need", maxRate)
	case c.duration <= 0:
		return errors.New("-duration must be more than 0")
	case c.accounts < 2:
		return errors.New("-accounts must be at least 2, to move money between")
	case c.fund <= 0 || c.maxAmount <= 0:
		return errors.New("-fund and -max-amount must be more than 0")
	case c.retryShare < 0 || c.retryShare > 1:
		return errors.New("-retries must be from 0 to 1")
	case c.maxInFlight < 1:
		return errors.New("-max-in-flight must be at least 1")
	case c.hot != "" && c.hot != hotInto && c.hot != hotDeposits:
		return fmt.Errorf("-hot must be %q or %q", hotInto, hotDeposits)
	case c.shards != 0 && (c.hot != hotInto || c.shards < 2):
		return errors.New("-shards must be at least 2, with -hot into (the ledger refuses more than it allows)")
	}
	return nil
}

func run(ctx context.Context, cfg config, client *http.Client, out io.Writer) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	runID := strconv.FormatInt(time.Now().UnixNano(), 36) // keeps this run's keys apart from earlier runs'

	if _, err := fmt.Fprintf(out, "Opening %d accounts and funding each with %s...\n", cfg.accounts, pounds(cfg.fund)); err != nil {
		return err
	}
	accounts, err := openAccounts(ctx, client, cfg, runID)
	if err != nil {
		return err
	}
	if cfg.shards > 0 {
		if _, err := fmt.Fprintf(out, "Splitting the first account into %d shards...\n", cfg.shards); err != nil {
			return err
		}
		if err := splitAccount(ctx, client, cfg.ledgerURL, accounts[0], cfg.shards); err != nil {
			return err
		}
	}

	if _, err := fmt.Fprintf(out, "Posting %g journals a second for %s%s (Ctrl-C to stop early)...\n", cfg.rate, cfg.duration, hotNote[cfg.hot]); err != nil {
		return err
	}
	gen := newGenerator(accounts, cfg.maxAmount, cfg.retryShare, runID)
	gen.hot = cfg.hot
	stats := &stats{}
	start := time.Now()
	load(ctx, cfg, func(ctx context.Context) {
		j := gen.next()
		status, took, err := postJSON(ctx, client, cfg.ledgerURL+"/journals", j)
		if err == nil && status == http.StatusCreated {
			gen.posted(j) // only journals that moved money can be retried
		}
		stats.add(status, took, err)
	}, stats)

	_, err = io.WriteString(out, stats.summary(time.Since(start)))
	return err
}

// load calls post cfg.rate times a second for cfg.duration, or until ctx
// ends, each in its own goroutine, with at most cfg.maxInFlight at once. A
// tick that finds them all busy is skipped, not queued: queueing would hide
// that the ledger can't keep up, and then fire a burst when it recovered.
func load(ctx context.Context, cfg config, post func(context.Context), s *stats) {
	ctx, cancel := context.WithTimeout(ctx, cfg.duration)
	defer cancel()
	ticker := time.NewTicker(time.Duration(float64(time.Second) / cfg.rate))
	defer ticker.Stop()

	slots := make(chan struct{}, cfg.maxInFlight)
	var wg sync.WaitGroup
	defer wg.Wait() // let the requests already sent finish
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			select {
			case slots <- struct{}{}:
				wg.Go(func() {
					defer func() { <-slots }()
					// A request already sent finishes even if the run ends, so
					// its answer is counted. postJSONBody gives it a deadline.
					post(context.WithoutCancel(ctx))
				})
			default:
				s.skip()
			}
		}
	}
}

// openAccounts opens cfg.accounts GBP accounts and deposits cfg.fund into
// each, from the GBP funding account.
func openAccounts(ctx context.Context, client *http.Client, cfg config, runID string) ([]string, error) {
	ids := make([]string, cfg.accounts)
	for i := range ids {
		status, body, err := postJSONBody(ctx, client, cfg.accountURL+"/accounts", map[string]string{
			"customer_id": "c0ffee00-0000-4000-8000-000000000001",
			"holder_name": fmt.Sprintf("Load test %d", i+1),
			"currency":    "GBP",
		})
		if err != nil {
			return nil, fmt.Errorf("open an account at %s (is make dev running?): %w", cfg.accountURL, err)
		}
		if status != http.StatusCreated {
			return nil, fmt.Errorf("open an account at %s: status %d: %s", cfg.accountURL, status, body)
		}
		var acc struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &acc); err != nil || acc.ID == "" {
			return nil, fmt.Errorf("open an account: unexpected answer %s", body)
		}
		ids[i] = acc.ID

		status, body, err = postJSONBody(ctx, client, cfg.ledgerURL+"/journals",
			transfer("fund-"+runID+"-"+acc.ID, gbpFunding, acc.ID, cfg.fund))
		if err != nil {
			return nil, fmt.Errorf("fund account %s at %s: %w", acc.ID, cfg.ledgerURL, err)
		}
		if status != http.StatusCreated {
			return nil, fmt.Errorf("fund account %s at %s: status %d: %s", acc.ID, cfg.ledgerURL, status, body)
		}
	}
	return ids, nil
}

// splitAccount splits account into n shards with the ledger.
func splitAccount(ctx context.Context, client *http.Client, ledgerURL, account string, n int) error {
	status, body, err := postJSONBody(ctx, client, ledgerURL+"/accounts/"+account+"/shards", map[string]int{"shards": n})
	if err != nil {
		return fmt.Errorf("split account %s: %w", account, err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("split account %s: status %d: %s", account, status, body)
	}
	return nil
}

// journal is a POST /journals body (proto/ledger/v1).
type journal struct {
	IdempotencyKey string  `json:"idempotency_key"`
	Currency       string  `json:"currency"`
	Entries        []entry `json:"entries"`
}

type entry struct {
	AccountID string `json:"account_id"`
	Amount    int64  `json:"amount"`
}

func transfer(key, from, to string, pence int64) journal {
	return journal{IdempotencyKey: key, Currency: "GBP", Entries: []entry{{from, -pence}, {to, pence}}}
}

// The -hot modes.
const (
	hotInto     = "into"
	hotDeposits = "deposits"
)

var hotNote = map[string]string{
	hotInto:     ", every transfer into the first account",
	hotDeposits: ", every journal a deposit from the funding account",
}

// generator makes the journals to post: random transfers between two
// different accounts (or, with hot, ones that all touch one account), and
// now and then a retry of one already posted.
type generator struct {
	mu         sync.Mutex
	accounts   []string
	hot        string // "" (spread), hotInto or hotDeposits
	maxAmount  int64
	retryShare float64
	runID      string
	n          int
	// pool holds the last retryPoolSize journals that were posted (a 201),
	// as a ring: next overwrites the oldest. Only posted ones, so a retry
	// always answers 200 with the first journal, and the summary's 200s count
	// retries (a refused one would get its 412 again).
	pool     [retryPoolSize]journal
	poolLen  int
	poolNext int
}

func newGenerator(accounts []string, maxAmount int64, retryShare float64, runID string) *generator {
	return &generator{accounts: accounts, maxAmount: maxAmount, retryShare: retryShare, runID: runID}
}

func (g *generator) next() journal {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.poolLen > 0 && float64(randN(1_000_000)) < g.retryShare*1_000_000 {
		return g.pool[randN(g.poolLen)] // the same request again: a retry
	}
	g.n++
	key, pence := fmt.Sprintf("load-%s-%d", g.runID, g.n), 1+int64(randN(int(g.maxAmount)))
	switch g.hot {
	case hotInto: // from any other account into the first
		return transfer(key, g.accounts[1+randN(len(g.accounts)-1)], g.accounts[0], pence)
	case hotDeposits: // from the funding account into any account
		return transfer(key, gbpFunding, g.accounts[randN(len(g.accounts))], pence)
	}
	from := randN(len(g.accounts))
	to := randN(len(g.accounts) - 1)
	if to >= from {
		to++ // never the same account twice in one journal
	}
	return transfer(key, g.accounts[from], g.accounts[to], pence)
}

// posted adds j, which the ledger has just posted, to the journals retries
// pick from.
func (g *generator) posted(j journal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pool[g.poolNext] = j
	g.poolNext = (g.poolNext + 1) % retryPoolSize
	g.poolLen = min(g.poolLen+1, retryPoolSize)
}

// randN returns a random int from 0 to n-1. It uses crypto/rand, which is as
// easy as math/rand here and needs no explaining to a security linter.
func randN(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		panic(err) // crypto/rand doesn't fail on any supported platform
	}
	return int(v.Int64())
}

func postJSON(ctx context.Context, client *http.Client, url string, v any) (status int, took time.Duration, err error) {
	start := time.Now()
	status, _, err = postJSONBody(ctx, client, url, v)
	return status, time.Since(start), err
}

func postJSONBody(ctx context.Context, client *http.Client, url string, v any) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	b, err := json.Marshal(v)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, body, err
}

// stats collects what happened to every request.
type stats struct {
	mu       sync.Mutex
	byStatus map[int]int
	answered int
	errors   int
	skipped  int
	// latencies is a fair sample of at most latencySamples answered
	// requests' latencies (reservoir sampling): every request has the same
	// chance of being in it, however long the run, so the percentiles stay
	// right while memory stays flat.
	latencies []time.Duration
}

func (s *stats) add(status int, took time.Duration, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.errors++
		return
	}
	if s.byStatus == nil {
		s.byStatus = map[int]int{}
	}
	s.byStatus[status]++
	s.answered++
	if len(s.latencies) < latencySamples {
		s.latencies = append(s.latencies, took)
	} else if i := randN(s.answered); i < latencySamples {
		s.latencies[i] = took // keep this one in place of a random earlier one
	}
}

func (s *stats) skip() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skipped++
}

// summary describes the run, after it has ended.
func (s *stats) summary(elapsed time.Duration) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	sent := s.answered + s.errors
	fmt.Fprintf(&b, "\nSent %d requests in %s: %.1f a second.\n", sent, elapsed.Round(time.Millisecond), float64(sent)/elapsed.Seconds())
	rows := []struct {
		label string
		n     int
	}{
		{"201 posted (money moved)", s.byStatus[http.StatusCreated]},
		{"200 retried (same key, nothing moved)", s.byStatus[http.StatusOK]},
		{"412 refused (insufficient funds and other rules)", s.byStatus[http.StatusPreconditionFailed]},
		{"other 4xx", s.count(400, 499) - s.byStatus[http.StatusPreconditionFailed]},
		{"5xx", s.count(500, 599)},
		{"no answer (connection or timeout)", s.errors},
		{"skipped (max-in-flight reached)", s.skipped},
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "  %-50s %d\n", r.label, r.n)
	}
	if s.answered > 0 {
		fmt.Fprintf(&b, "Latency: p50 %s, p95 %s, p99 %s\n",
			percentile(s.latencies, 50), percentile(s.latencies, 95), percentile(s.latencies, 99))
	}
	return b.String()
}

// count adds up the requests answered with a status from lo to hi.
func (s *stats) count(lo, hi int) int {
	n := 0
	for status, c := range s.byStatus {
		if status >= lo && status <= hi {
			n += c
		}
	}
	return n
}

// percentile returns the p-th percentile of ds (nearest rank), rounded for
// printing. ds must not be empty.
func percentile(ds []time.Duration, p int) time.Duration {
	sorted := slices.Clone(ds)
	slices.Sort(sorted)
	i := (len(sorted)*p + 99) / 100 // the nearest rank, 1-based
	return sorted[max(i, 1)-1].Round(10 * time.Microsecond)
}

func pounds(pence int64) string { return fmt.Sprintf("£%d.%02d", pence/100, pence%100) }
