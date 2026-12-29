package axo

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Persist an unresolved attempt before allowing I/O. If recording a known
// cooldown fails or the process exits mid-attempt, reopening this marker must
// fail closed rather than assume that the station did not ask us to wait.
const duduAdmissionPending = "pending\n"

type duduAdmission struct {
	mu       sync.Mutex
	path     string
	now      func() time.Time
	loaded   bool
	inFlight bool
	until    time.Time
	fault    error
}

func newDuduAdmission(dir string) *duduAdmission {
	return &duduAdmission{path: filepath.Join(dir, "dudu-admission"), now: time.Now}
}

func (a *duduAdmission) acquire() (func(*http.Response), func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.loaded {
		a.loaded = true
		data, err := os.ReadFile(a.path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			a.fault = err
		case string(data) == duduAdmissionPending:
			a.fault = errors.New("prior attempt unresolved; inspect the station cooldown before clearing state")
		default:
			a.until, a.fault = time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
		}
	}
	if a.fault != nil {
		return nil, nil, NewDuduAdmissionError("dudu_state_unavailable", "Dudu admission state is unavailable", a.fault)
	}
	now := a.now()
	if a.inFlight || a.until.After(now) {
		return nil, nil, duduAdmissionWait(a.until, now, a.inFlight)
	}
	if err := a.save(duduAdmissionPending); err != nil {
		a.fault = err
		return nil, nil, NewDuduAdmissionError("dudu_state_unavailable", "Dudu admission state could not be reserved", err)
	}
	a.inFlight = true
	a.until = a.now().Add(duduAdmissionInterval)
	settled := false
	settle := func() {
		if !settled {
			a.fault = a.save(a.until.UTC().Format(time.RFC3339Nano) + "\n")
			settled = true
		}
	}
	released := false
	return func(resp *http.Response) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if resp.StatusCode == http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "" {
			if retryAt := duduRetryAt(a.now(), resp.Header); retryAt.After(a.until) {
				a.until = retryAt
			}
		}
		settle()
	}, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if released {
			return
		}
		released = true
		settle()
		a.inFlight = false
	}, nil
}

// The generic tracker caps Retry-After at five minutes. Dudu must honor the
// entire requested delay; large delta-seconds saturate at the last stored date.
func duduRetryAt(now time.Time, headers http.Header) time.Time {
	until := now.Add(duduAdmissionInterval)
	limit := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	for _, value := range headers.Values("Retry-After") {
		value = strings.TrimSpace(value)
		if date, err := http.ParseTime(value); err == nil {
			if date.After(until) {
				until = date
			}
			continue
		}
		if value == "" || strings.Trim(value, "0123456789") != "" {
			continue
		}
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds >= uint64(limit.Unix()-now.Unix()) {
			return limit
		}
		date := time.Unix(now.Unix()+int64(seconds), int64(now.Nanosecond()))
		if date.After(until) {
			until = date
		}
	}
	return until
}

func (a *duduAdmission) save(data string) error {
	file, err := os.CreateTemp(filepath.Dir(a.path), ".dudu-admission-*")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	_, err = file.WriteString(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write admission state: %w", err)
	}
	return os.Rename(name, a.path)
}
