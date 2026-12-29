package axo

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/streams"
)

// All instances use the same calendar regardless of the host's local zone.
var trafficZone = time.FixedZone("UTC+8", 8*60*60)

type trafficBytes struct {
	Upload   int64 `json:"upload_bytes"`
	Download int64 `json:"download_bytes"`
}

type trafficFile struct {
	Started time.Time                       `json:"started_at"`
	Months  map[string]map[int]trafficBytes `json:"months"`
}

type trafficLedger struct {
	mu            sync.Mutex
	data          trafficFile
	path          string
	dirty, failed bool
	current       string
	from, until   time.Time
	quit, done    chan struct{}
}

func validTrafficMonth(key string) bool {
	_, err := time.Parse("2006-01", key)
	return err == nil
}

func (d trafficFile) valid() bool {
	if d.Started.IsZero() || d.Months == nil {
		return false
	}
	for key, entries := range d.Months {
		if !validTrafficMonth(key) || entries == nil {
			return false
		}
		for id, b := range entries {
			if id < 1 || b.Upload < 0 || b.Download < 0 {
				return false
			}
		}
	}
	return true
}

func openTrafficLedger(path string) *trafficLedger {
	l := &trafficLedger{path: path, quit: make(chan struct{}), done: make(chan struct{})}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		l.data = trafficFile{Started: time.Now().In(trafficZone).Truncate(time.Second), Months: make(map[string]map[int]trafficBytes)}
		l.dirty = true
	case err != nil || json.Unmarshal(raw, &l.data) != nil || !l.data.valid():
		// Never replace a damaged/unknown ledger with a misleading zero, or
		// prevent the gateway itself from serving traffic.
		slog.Warn("proxy traffic unavailable: check instance-local proxy-traffic.json")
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

func (l *trafficLedger) stop() {
	if l != nil {
		close(l.quit)
		<-l.done
	}
}

// One writer. Disk I/O and encoding never block an SSE reader. Updates while
// the snapshot is written mark the next batch dirty, including after a retry.
func (l *trafficLedger) flush() {
	l.mu.Lock()
	if !l.dirty {
		l.mu.Unlock()
		return
	}
	d := trafficFile{Started: l.data.Started, Months: make(map[string]map[int]trafficBytes, len(l.data.Months))}
	for key, entries := range l.data.Months {
		d.Months[key] = maps.Clone(entries)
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
		slog.Warn("could not persist proxy traffic; retrying")
	}
}

func (d trafficFile) save(path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".proxy-traffic-*.tmp")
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

func (l *trafficLedger) add(at time.Time, id, up, down int) {
	if up == 0 && down == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// Check both bounds: two concurrent reads can straddle midnight and
	// acquire the lock out of order. No date formatting on the hot path.
	if at.Before(l.from) || !at.Before(l.until) {
		y, m, _ := at.In(trafficZone).Date()
		l.from = time.Date(y, m, 1, 0, 0, 0, 0, trafficZone)
		l.until = l.from.AddDate(0, 1, 0)
		l.current = l.from.Format("2006-01")
		if l.data.Months[l.current] == nil {
			l.data.Months[l.current] = make(map[int]trafficBytes)
		}
	}
	entries := l.data.Months[l.current]
	b := entries[id]
	b.Upload += int64(up)
	b.Download += int64(down)
	entries[id] = b
	l.dirty = true
}

func (l *trafficLedger) meter(id int, proxied bool) httpclient.BodyMeter {
	if l == nil || id <= 0 || !proxied {
		return nil
	}
	return func(up, down int) { l.add(time.Now(), id, up, down) }
}

type proxyTrafficExecutor struct {
	pipeline.Executor
	meter httpclient.BodyMeter
}

// MeterChannelProxy pins the selected channel, not the mutable request or
// node. A new attempt (even a retry) has its own executor and meter.
func MeterChannelProxy(next pipeline.Executor, id int, proxy *httpclient.ProxyConfig, target string) pipeline.Executor {
	s, err := activeStore()
	if err != nil || next == nil {
		return next
	}
	via, _ := standardProxyURL(proxy, target)
	if meter := s.traffic.meter(id, via != ""); meter != nil {
		next = proxyTrafficExecutor{next, meter}
	}
	return s.observeAttempt(next, id, via)
}

func (e proxyTrafficExecutor) Do(ctx context.Context, r *httpclient.Request) (*httpclient.Response, error) {
	return e.Executor.Do(httpclient.WithBodyMeter(ctx, e.meter, false), r)
}
func (e proxyTrafficExecutor) DoStream(ctx context.Context, r *httpclient.Request) (streams.Stream[*httpclient.StreamEvent], error) {
	return e.Executor.DoStream(httpclient.WithBodyMeter(ctx, e.meter, false), r)
}

type trafficRow struct {
	ID   int    `json:"channel_id"`
	Name string `json:"name"`
	trafficBytes
}

type trafficView struct {
	Month   string       `json:"month"`
	Current string       `json:"current_month"`
	Months  []string     `json:"months"`
	Started time.Time    `json:"started_at"`
	Failed  bool         `json:"save_failed"`
	Rows    []trafficRow `json:"rows"`
}

func (l *trafficLedger) view(now time.Time, month string) trafficView {
	current := now.In(trafficZone).Format("2006-01")
	if month == "" {
		month = current
	}
	l.mu.Lock()
	v := trafficView{Month: month, Current: current, Months: []string{current}, Started: l.data.Started, Failed: l.failed,
		Rows: make([]trafficRow, 0, len(l.data.Months[month]))}
	for key := range l.data.Months {
		if key != current {
			v.Months = append(v.Months, key)
		}
	}
	for id, b := range l.data.Months[month] {
		v.Rows = append(v.Rows, trafficRow{ID: id, trafficBytes: b})
	}
	l.mu.Unlock()
	slices.Sort(v.Months)
	slices.Reverse(v.Months)
	return v
}

func (api restAPI) proxyTraffic(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	s := restStore(c)
	if s == nil {
		return
	}
	month := c.Query("month")
	if month != "" && !validTrafficMonth(month) {
		c.JSON(400, gin.H{"error": "expected YYYY-MM"})
		return
	}
	if s.traffic == nil || api.client == nil {
		c.JSON(503, gin.H{"error": "proxy traffic unavailable"})
		return
	}
	v := s.traffic.view(time.Now(), month)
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
			v.Rows[i].Name = names[v.Rows[i].ID]
		}
	}
	c.JSON(200, v)
}
