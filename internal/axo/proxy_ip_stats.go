package axo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

// Per-channel, per-exit-IP outcome ledger. The exit IP is the one the proxy
// health probe last measured for that channel's proxy address, so an attempt
// stays attributed to the address that actually carried it instead of to a
// later probe result. Nothing here issues a new probe or a new request.
const ipStatsRetentionDays = 14

type ipStatEntry struct {
	Region     string         `json:"region,omitempty"`
	Success    int            `json:"success"`
	Failure    int            `json:"failure"`
	Statuses   map[string]int `json:"statuses,omitempty"`
	LatencyMS  int64          `json:"latency_ms_total"`
	LatencyN   int64          `json:"latency_samples"`
	FirstMS    int64          `json:"first_token_ms_total"`
	FirstN     int64          `json:"first_token_samples"`
	LastSeenAt time.Time      `json:"last_seen_at"`
}

type ipStatsFile struct {
	Started time.Time                         `json:"started_at"`
	Days    map[string]map[string]ipStatEntry `json:"days"`
}

type ipStatsLedger struct {
	mu            sync.Mutex
	data          ipStatsFile
	path          string
	dirty, failed bool
	quit, done    chan struct{}
}

func validIPStatsDay(key string) bool {
	_, err := time.ParseInLocation("2006-01-02", key, trafficZone)
	return err == nil
}

func (d ipStatsFile) valid() bool {
	if d.Started.IsZero() || d.Days == nil {
		return false
	}
	for key, entries := range d.Days {
		if !validIPStatsDay(key) || entries == nil {
			return false
		}
		for id, e := range entries {
			if id == "" || e.Success < 0 || e.Failure < 0 || e.LatencyN < 0 || e.FirstN < 0 {
				return false
			}
		}
	}
	return true
}

func ipStatKey(channelID int, ip string) string {
	return fmt.Sprintf("%d|%s", channelID, ip)
}

func openIPStatsLedger(path string) *ipStatsLedger {
	l := &ipStatsLedger{path: path, quit: make(chan struct{}), done: make(chan struct{})}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		l.data = ipStatsFile{Started: time.Now().In(trafficZone).Truncate(time.Second), Days: make(map[string]map[string]ipStatEntry)}
		l.dirty = true
	case err != nil || json.Unmarshal(raw, &l.data) != nil || !l.data.valid():
		// A damaged ledger must not stop the gateway or be replaced by zeros.
		slog.Warn("proxy IP statistics unavailable: check instance-local proxy-ip-stats.json")
		return nil
	}
	go func() {
		defer close(l.done)
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				l.flush()
			case <-l.quit:
				l.flush()
				return
			}
		}
	}()
	return l
}

func (l *ipStatsLedger) stop() {
	if l != nil {
		close(l.quit)
		<-l.done
	}
}

func (l *ipStatsLedger) flush() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if !l.dirty {
		l.mu.Unlock()
		return
	}
	d := ipStatsFile{Started: l.data.Started, Days: make(map[string]map[string]ipStatEntry, len(l.data.Days))}
	for key, entries := range l.data.Days {
		d.Days[key] = maps.Clone(entries)
	}
	l.dirty = false
	l.mu.Unlock()
	err := d.save(l.path)
	l.mu.Lock()
	warn := err != nil && !l.failed
	l.failed = err != nil
	l.dirty = l.dirty || l.failed
	l.mu.Unlock()
	if warn {
		slog.Warn("could not persist proxy IP statistics; retrying")
	}
}

func (d ipStatsFile) save(path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".proxy-ip-stats-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(d)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// record adds one attempt. Attempts without a measured exit IP are skipped:
// an unknown address would otherwise dominate the table without telling an
// operator which exit to change.
func (l *ipStatsLedger) record(at time.Time, channelID int, ip, region string, status int, ok bool, latency time.Duration, firstToken time.Duration, firstSeen bool) {
	if l == nil || channelID <= 0 || ip == "" {
		return
	}
	day := at.In(trafficZone).Format("2006-01-02")
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.data.Days[day] == nil {
		l.data.Days[day] = make(map[string]ipStatEntry)
	}
	key := ipStatKey(channelID, ip)
	e := l.data.Days[day][key]
	if region != "" {
		e.Region = region
	}
	if ok {
		e.Success++
	} else {
		e.Failure++
	}
	if status > 0 {
		if e.Statuses == nil {
			e.Statuses = make(map[string]int, 2)
		}
		e.Statuses[fmt.Sprintf("%d", status)]++
	}
	if latency >= 0 {
		e.LatencyMS += latency.Milliseconds()
		e.LatencyN++
	}
	if firstSeen {
		e.FirstMS += firstToken.Milliseconds()
		e.FirstN++
	}
	e.LastSeenAt = at
	l.data.Days[day][key] = e
	l.pruneLocked(at)
	l.dirty = true
}

// pruneLocked drops whole days older than the retention window so the file
// stays bounded without rewriting individual entries.
func (l *ipStatsLedger) pruneLocked(now time.Time) {
	cutoff := now.In(trafficZone).AddDate(0, 0, -ipStatsRetentionDays).Format("2006-01-02")
	for day := range l.data.Days {
		if day < cutoff {
			delete(l.data.Days, day)
		}
	}
}

type ipStatsRow struct {
	ChannelID    int            `json:"channel_id"`
	Name         string         `json:"name"`
	IP           string         `json:"ip"`
	Region       string         `json:"region,omitempty"`
	Success      int            `json:"success"`
	Failure      int            `json:"failure"`
	Statuses     map[string]int `json:"statuses,omitempty"`
	AvgLatencyMS int64          `json:"avg_latency_ms"`
	AvgFirstMS   int64          `json:"avg_first_token_ms"`
	LastSeenAt   time.Time      `json:"last_seen_at"`
}

type ipStatsView struct {
	Days    int          `json:"days"`
	Started time.Time    `json:"started_at"`
	Failed  bool         `json:"save_failed"`
	Rows    []ipStatsRow `json:"rows"`
}

// view aggregates the last `days` calendar days (including today) by channel
// and exit IP. Rows are ordered by failures, then attempts, then recent use so
// a persistently failing exit surfaces first.
func (l *ipStatsLedger) view(now time.Time, days int) ipStatsView {
	if days < 1 {
		days = 7
	}
	if days > ipStatsRetentionDays {
		days = ipStatsRetentionDays
	}
	local := now.In(trafficZone)
	start := local.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	today := local.Format("2006-01-02")

	l.mu.Lock()
	v := ipStatsView{Days: days, Started: l.data.Started, Failed: l.failed}
	merged := make(map[string]ipStatsRow)
	latency := make(map[string][2]int64)
	first := make(map[string][2]int64)
	statuses := make(map[string]map[string]int)
	last := make(map[string]time.Time)
	for day, entries := range l.data.Days {
		if day < start || day > today {
			continue
		}
		for key, e := range entries {
			id, ip, _ := strings.Cut(key, "|")
			row := merged[key]
			if row.IP == "" {
				row.IP = ip
				fmt.Sscanf(id, "%d", &row.ChannelID)
			}
			if e.Region != "" {
				row.Region = e.Region
			}
			row.Success += e.Success
			row.Failure += e.Failure
			if len(e.Statuses) > 0 {
				if statuses[key] == nil {
					statuses[key] = make(map[string]int, len(e.Statuses))
				}
				for code, n := range e.Statuses {
					statuses[key][code] += n
				}
			}
			c := latency[key]
			c[0] += e.LatencyMS
			c[1] += e.LatencyN
			latency[key] = c
			f := first[key]
			f[0] += e.FirstMS
			f[1] += e.FirstN
			first[key] = f
			if e.LastSeenAt.After(last[key]) {
				last[key] = e.LastSeenAt
			}
			merged[key] = row
		}
	}
	l.mu.Unlock()

	v.Rows = make([]ipStatsRow, 0, len(merged))
	for key, row := range merged {
		if n := latency[key][1]; n > 0 {
			row.AvgLatencyMS = latency[key][0] / n
		}
		if n := first[key][1]; n > 0 {
			row.AvgFirstMS = first[key][0] / n
		}
		row.Statuses = statuses[key]
		row.LastSeenAt = last[key]
		v.Rows = append(v.Rows, row)
	}
	slices.SortFunc(v.Rows, func(a, b ipStatsRow) int {
		if a.Failure != b.Failure {
			return b.Failure - a.Failure
		}
		if a.Success+a.Failure != b.Success+b.Failure {
			return (b.Success + b.Failure) - (a.Success + a.Failure)
		}
		if !a.LastSeenAt.Equal(b.LastSeenAt) {
			return b.LastSeenAt.Compare(a.LastSeenAt)
		}
		if a.ChannelID != b.ChannelID {
			return a.ChannelID - b.ChannelID
		}
		return strings.Compare(a.IP, b.IP)
	})
	return v
}

// sample returns the last measured exit identity for one proxy address. It
// never triggers a probe; an unchecked preset stays unknown.
func (s *proxyHealthService) sample(address string) (string, string) {
	if s == nil || address == "" {
		return "", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.samples[address]
	if row.Status != "available" {
		return "", ""
	}
	return row.IP, row.Region
}

func (s *runtimeStore) proxySample(address string) (string, string) {
	s.mu.RLock()
	h := s.proxyHealth
	s.mu.RUnlock()
	return h.sample(address)
}

// proxyAddressOf reduces a proxy URL to the canonical host:port the health
// probe keys its samples by. Credentials are not part of that key.
func proxyAddressOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Host
}

// observeAttempt wraps an executor that was built for one channel attempt. The
// same channel never reaches two wrappers: Protected channels acquire their
// executor here, and only unprotected channels pass MeterChannelProxy.
func (s *runtimeStore) observeAttempt(next pipeline.Executor, channelID int, proxyRaw string) pipeline.Executor {
	if s == nil || next == nil || s.ipStats == nil || channelID <= 0 {
		return next
	}
	address := proxyAddressOf(proxyRaw)
	if address == "" {
		return next
	}
	return observedExecutor{Executor: next, ledger: s.ipStats, channelID: channelID, address: address, sample: s.proxySample}
}

// observedExecutor records one attempt's outcome against the channel and the
// exit IP measured for its proxy at dispatch. The traffic meter stays a
// separate wrapper: it counts bytes, this counts attempts and latency.
type observedExecutor struct {
	pipeline.Executor

	ledger    *ipStatsLedger
	channelID int
	address   string
	sample    func(string) (string, string)
}

// OnFirstProviderEvent forwards the transport's lifecycle hook: the pipeline
// uses it to end the first-event timer, so wrapping must not hide it.
func (e observedExecutor) OnFirstProviderEvent(f func()) {
	if hook, ok := e.Executor.(interface{ OnFirstProviderEvent(func()) }); ok {
		hook.OnFirstProviderEvent(f)
	}
}

func (e observedExecutor) Do(ctx context.Context, r *httpclient.Request) (*httpclient.Response, error) {
	ip, region := e.sample(e.address)
	started := time.Now()
	res, err := e.Executor.Do(ctx, r)
	status := 0
	if res != nil {
		status = res.StatusCode
	}
	e.ledger.record(started, e.channelID, ip, region, status, err == nil && status > 0 && status < 400, time.Since(started), 0, false)
	return res, err
}

func (e observedExecutor) DoStream(ctx context.Context, r *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	ip, region := e.sample(e.address)
	started := time.Now()
	stream, err := e.Executor.DoStream(ctx, r)
	if err != nil {
		e.ledger.record(started, e.channelID, ip, region, 0, false, time.Since(started), 0, false)
		return nil, err
	}
	if stream == nil {
		return stream, nil
	}
	return &observedStream{
		Stream: stream,
		start:  started,
		ctx:    ctx,
		record: func(ok bool, first, total time.Duration, firstSeen bool) {
			// A cancel before any event is not the exit's outcome.
			if !firstSeen && ctx.Err() != nil {
				return
			}
			e.ledger.record(started, e.channelID, ip, region, 0, ok, total, first, firstSeen)
		},
	}, nil
}

// observedStream reports exactly one outcome per stream. The first delivered
// event marks first-token latency; a clean end or close is a success, while a
// transport error is a failure.
type observedStream struct {
	streams.Stream[*httpclient.StreamEvent]
	record func(ok bool, first, total time.Duration, firstSeen bool)
	ctx    context.Context
	start  time.Time
	first  time.Time
	once   sync.Once
}

func (s *observedStream) Next() bool {
	ok := s.Stream.Next()
	if ok && s.first.IsZero() {
		s.first = time.Now()
	}
	if !ok {
		s.finish(s.Stream.Err() == nil)
	}
	return ok
}

func (s *observedStream) Close() error {
	err := s.Stream.Close()
	s.finish(err == nil)
	return err
}

func (s *observedStream) finish(ok bool) {
	s.once.Do(func() {
		now := time.Now()
		if s.start.IsZero() {
			s.start = now
		}
		var first time.Duration
		if !s.first.IsZero() {
			first = s.first.Sub(s.start)
		}
		s.record(ok, first, now.Sub(s.start), !s.first.IsZero())
	})
}

func (api restAPI) proxyIPStats(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	s := restStore(c)
	if s == nil {
		return
	}
	days := 7
	if raw := c.Query("days"); raw != "" {
		if _, err := fmt.Sscan(raw, &days); err != nil || days < 1 || days > ipStatsRetentionDays {
			c.JSON(400, gin.H{"error": "expected days between 1 and %d", "max": ipStatsRetentionDays})
			return
		}
	}
	if s.ipStats == nil || api.client == nil {
		c.JSON(503, gin.H{"error": "proxy IP statistics unavailable"})
		return
	}
	v := s.ipStats.view(time.Now(), days)
	if len(v.Rows) != 0 {
		ctx, cancel := context.WithTimeout(c.Request.Context(), restDBTimeout)
		defer cancel()
		channels, err := api.client.Channel.Query().Where(channel.DeletedAtEQ(0)).Select(channel.FieldID, channel.FieldName).All(ctx)
		if err != nil {
			c.JSON(503, gin.H{"error": "channel names unavailable"})
			return
		}
		names := make(map[int]string, len(channels))
		for _, ch := range channels {
			names[ch.ID] = ch.Name
		}
		for i := range v.Rows {
			v.Rows[i].Name = names[v.Rows[i].ChannelID]
		}
	}
	c.JSON(200, v)
}
