package axo

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/authz"
)

const proxyHealthCooldown = 30 * time.Second

type proxyHealthRow struct {
	ID       string `json:"id"`
	Address  string `json:"address"`
	Checking bool   `json:"checking,omitempty"`
	proxyMeasurement
}

type proxyHealthSnapshot struct {
	Interval int              `json:"interval_minutes"`
	Running  bool             `json:"running"`
	Rows     []proxyHealthRow `json:"rows"`
}

type healthCatalogFunc func(context.Context) ([]proxyHealthTarget, error)

type proxyHealthService struct {
	path    string
	lookup  healthCatalogFunc
	measure func(context.Context, proxyHealthTarget) proxyMeasurement
	minute  time.Duration
	ctx     context.Context
	cancel  context.CancelFunc
	wake    chan struct{}
	workers sync.WaitGroup

	mu             sync.Mutex
	minutes        int
	running        bool
	auto           bool
	currentID      string
	currentAddress string
	cancelRun      context.CancelFunc
	epoch          uint64
	samples        map[string]proxyHealthRow // by address; ID also authenticates the measured proxy configuration
}

func allowedHealthInterval(n int) bool { return n == 0 || n == 15 || n == 30 || n == 60 }

func newProxyHealthService(path string, list healthCatalogFunc, measure func(context.Context, proxyHealthTarget) proxyMeasurement, minute time.Duration) (*proxyHealthService, error) {
	var pref struct {
		Minutes *int `json:"interval_minutes"`
	}
	data, err := os.ReadFile(path)
	interval := 0
	if err == nil {
		if json.Unmarshal(data, &pref) != nil || pref.Minutes == nil || !allowedHealthInterval(*pref.Minutes) {
			return nil, errors.New("invalid local proxy check schedule")
		}
		interval = *pref.Minutes
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &proxyHealthService{path: path, lookup: list, measure: measure, minute: minute, ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, 1), minutes: interval, samples: make(map[string]proxyHealthRow)}
	s.workers.Add(1)
	go s.clock()
	return s, nil
}

func (s *proxyHealthService) clock() {
	defer s.workers.Done()
	var timer *time.Timer
	for {
		s.mu.Lock()
		n := s.minutes
		s.mu.Unlock()
		var tick <-chan time.Time
		if n != 0 {
			if timer == nil {
				timer = time.NewTimer(time.Duration(n) * s.minute)
				defer timer.Stop()
			} else {
				timer.Reset(time.Duration(n) * s.minute)
			}
			tick = timer.C
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
			if timer != nil {
				timer.Stop()
			}
		case <-tick:
			s.begin(proxyHealthTarget{}, true)
		}
	}
}

func (s *proxyHealthService) stop() {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.workers.Wait()
}

func (s *proxyHealthService) setInterval(n int) error {
	s.mu.Lock()
	if !allowedHealthInterval(n) || s.ctx.Err() != nil {
		s.mu.Unlock()
		return errors.New("invalid schedule or instance stopped")
	}
	old := s.minutes
	if n == old {
		s.mu.Unlock()
		return nil
	}
	// Only cadence is persisted, never an IP, hostname, password or sampling target.
	f, err := os.CreateTemp(filepath.Dir(s.path), ".proxy-health-*.tmp")
	if err == nil {
		defer os.Remove(f.Name())
		_, err = f.WriteString(`{"interval_minutes":` + strconv.Itoa(n) + "}\n")
		if err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Rename(f.Name(), s.path)
		}
	}
	if err != nil {
		s.mu.Unlock()
		return err
	}
	s.minutes = n
	if n == 0 && s.auto && s.cancelRun != nil {
		s.cancelRun()
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	if old == 0 && n != 0 {
		s.begin(proxyHealthTarget{}, true)
	}
	return nil
}

func (s *proxyHealthService) snapshot(targets []proxyHealthTarget) proxyHealthSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := proxyHealthSnapshot{Interval: s.minutes, Running: s.running, Rows: make([]proxyHealthRow, 0, len(targets))}
	for _, t := range targets {
		r := s.samples[t.Address]
		if r.ID != t.ID {
			r = proxyHealthRow{ID: t.ID, Address: t.Address, proxyMeasurement: proxyMeasurement{Status: "unchecked"}}
		}
		r.Checking = s.running && s.currentID == t.ID
		v.Rows = append(v.Rows, r)
	}
	return v
}

func (s *proxyHealthService) recentLocked(t proxyHealthTarget) bool {
	r := s.samples[t.Address]
	return r.ID == t.ID && r.CheckedAt != nil && time.Since(*r.CheckedAt) < proxyHealthCooldown
}

// No queue and no overlapping measurements, even across tabs or simultaneous timer ticks.
func (s *proxyHealthService) begin(target proxyHealthTarget, automatic bool) int {
	return s.beginSweep(target, automatic, false)
}

func (s *proxyHealthService) beginAll() int {
	return s.beginSweep(proxyHealthTarget{}, false, true)
}

func (s *proxyHealthService) beginSweep(target proxyHealthTarget, automatic, manualAll bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return http.StatusServiceUnavailable
	}
	sweep := automatic || manualAll
	if automatic && s.minutes == 0 || !sweep && target.ProxyURL == "" {
		return http.StatusConflict
	}
	if s.running || !sweep && s.recentLocked(target) {
		return http.StatusTooManyRequests
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.running, s.auto, s.currentID, s.cancelRun = true, automatic, target.ID, cancel
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		defer func() {
			cancel()
			s.mu.Lock()
			s.running, s.auto, s.currentID, s.currentAddress, s.cancelRun = false, false, "", "", nil
			s.mu.Unlock()
		}()
		if !sweep {
			s.one(ctx, target, false)
			return
		}
		list := func() ([]proxyHealthTarget, error) {
			return authz.RunWithSystemBypass(ctx, "axo-scheduled-proxy-health-inventory", s.lookup)
		}
		targets, err := list()
		if err != nil {
			return
		}
		catalogAt := time.Now()
		// A slow predecessor can outlive a preset edit. Re-resolve subsequent
		// IDs against the current catalog once the snapshot ages past 2s.
		probed := false
		for _, t := range targets {
			if ctx.Err() != nil {
				return
			}
			if t.ProxyURL == "" {
				continue
			}
			if probed && time.Since(catalogAt) >= 2*time.Second {
				fresh, err := list()
				if err != nil {
					return
				}
				catalogAt = time.Now()
				live, ok := findHealthTarget(fresh, t.ID)
				if !ok || live.ProxyURL == "" {
					continue
				}
				t = live
			}
			probed = s.one(ctx, t, manualAll) || probed
		}
	}()
	return http.StatusAccepted
}

func findHealthTarget(rows []proxyHealthTarget, id string) (proxyHealthTarget, bool) {
	for _, r := range rows {
		if r.ID == id {
			return r, true
		}
	}
	return proxyHealthTarget{}, false
}

func (s *proxyHealthService) one(ctx context.Context, t proxyHealthTarget, force bool) bool {
	s.mu.Lock()
	if ctx.Err() != nil || t.ProxyURL == "" || (!force && s.recentLocked(t)) {
		s.mu.Unlock()
		return false
	}
	epoch := s.epoch
	s.currentID, s.currentAddress = t.ID, t.Address
	s.mu.Unlock()
	m := s.measure(ctx, t)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() == nil && epoch == s.epoch {
		s.samples[t.Address] = proxyHealthRow{ID: t.ID, Address: t.Address, proxyMeasurement: m}
	}
	return true
}

func (s *proxyHealthService) invalidatePort(port int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	suffix := ":" + strconv.Itoa(port)
	if strings.HasSuffix(s.currentAddress, suffix) {
		s.epoch++
	}
	for address := range s.samples {
		if strings.HasSuffix(address, suffix) {
			delete(s.samples, address)
		}
	}
}

// group is already rooted at /admin/axo and guarded by restOwner. A fresh
// installation with no schedule starts no outbound work just by opening GET.
func registerProxyHealthRoutes(group *gin.RouterGroup, api restAPI) {
	var svc *proxyHealthService
	if store, err := activeStore(); err == nil {
		store.mu.Lock()
		if !store.closed && store.proxyHealth == nil {
			var loadErr error
			store.proxyHealth, loadErr = newProxyHealthService(filepath.Join(filepath.Dir(store.stateDir), "proxy-health.json"), api.proxyHealthTargets, measureProxy, time.Minute)
			if loadErr != nil {
				slog.Warn("proxy diagnostics unavailable: check the instance-local proxy-health.json")
			}
		}
		svc = store.proxyHealth
		store.mu.Unlock()
	}
	g := group.Group("/proxy-health", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if svc == nil || svc.ctx.Err() != nil {
			c.AbortWithStatusJSON(503, gin.H{"error": "proxy diagnostics unavailable"})
			return
		}
		if c.Request.Method != http.MethodGet {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
		}
		c.Next()
	})
	getTargets := func(c *gin.Context) ([]proxyHealthTarget, bool) {
		targets, err := svc.lookup(c.Request.Context())
		if err != nil {
			c.JSON(503, gin.H{"error": "proxy inventory unavailable"})
			return nil, false
		}
		return targets, true
	}
	g.GET("", func(c *gin.Context) {
		if targets, ok := getTargets(c); ok {
			c.JSON(200, svc.snapshot(targets))
		}
	})
	g.PUT("/schedule", func(c *gin.Context) {
		var in struct {
			Minutes *int `json:"interval_minutes"`
		}
		if !restDecode(c, &in) {
			return
		}
		if in.Minutes == nil || !allowedHealthInterval(*in.Minutes) {
			c.JSON(400, gin.H{"error": "unsupported interval"})
			return
		}
		if err := svc.setInterval(*in.Minutes); err != nil {
			c.JSON(503, gin.H{"error": "schedule not saved"})
			return
		}
		c.JSON(200, gin.H{"saved": true})
	})
	g.POST("/check", func(c *gin.Context) {
		var in struct {
			ID  string `json:"id"`
			All bool   `json:"all"`
		}
		if !restDecode(c, &in) {
			return
		}
		var code int
		if in.All {
			if in.ID != "" {
				c.JSON(400, gin.H{"error": "specify either id or all"})
				return
			}
			code = svc.beginAll()
		} else {
			if in.ID == "" || len(in.ID) > 256 {
				c.JSON(400, gin.H{"error": "invalid target ID"})
				return
			}
			targets, ok := getTargets(c)
			if !ok {
				return
			}
			t, ok := findHealthTarget(targets, in.ID)
			if !ok {
				c.JSON(404, gin.H{"error": "target no longer configured"})
				return
			}
			code = svc.begin(t, false)
		}
		switch code {
		case http.StatusAccepted:
			c.JSON(code, gin.H{"accepted": true})
		case http.StatusTooManyRequests:
			c.Header("Retry-After", "30")
			c.JSON(code, gin.H{"error": "busy or recently checked", "retry_after_seconds": 30})
		case http.StatusConflict:
			c.JSON(code, gin.H{"error": "proxy target unavailable"})
		default:
			c.JSON(code, gin.H{"error": "proxy diagnostics unavailable"})
		}
	})
}
