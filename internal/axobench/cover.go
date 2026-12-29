package axobench

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

var (
	ErrNoCover   = errors.New("当前实例无法生成作品缩略图")
	pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
)

const (
	maxCoverBytes = 8 << 20
	coverTimeout  = 15 * time.Second
)

type coverCall struct {
	done chan struct{}
	data []byte
	err  error
}

// Cover returns a cached 16:9 PNG thumbnail for a finished run's HTML work,
// rendering and persisting it atomically on first request.
func (s *Service) Cover(ctx context.Context, project int, id string) ([]byte, error) {
	r, err := s.record(project, id)
	if err != nil {
		return nil, ErrMissing
	}
	if r.Status == "running" {
		return nil, ErrMissing
	}

	base := filepath.Join(s.dir(project), r.ID)
	pngPath := base + ".png"
	if data, err := readCachedCover(pngPath); err == nil {
		return data, nil
	}

	html, err := s.Artifact(project, r.ID)
	if err != nil {
		return nil, ErrMissing
	}

	s.coverMu.Lock()
	if s.covers == nil {
		s.covers = make(map[string]*coverCall)
	}
	if existing, ok := s.covers[base]; ok {
		s.coverMu.Unlock()
		select {
		case <-existing.done:
			return existing.data, existing.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.coverMu.Unlock()
		return nil, ErrNoCover
	}
	s.wg.Add(1)
	s.mu.Unlock()

	call := &coverCall{done: make(chan struct{})}
	s.covers[base] = call
	s.coverMu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			s.coverMu.Lock()
			delete(s.covers, base)
			s.coverMu.Unlock()
			close(call.done)
		}()
		call.data, call.err = s.generateAndStoreCover(base, html)
	}()

	select {
	case <-call.done:
		return call.data, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) generateAndStoreCover(base, html string) ([]byte, error) {
	if data, err := readCachedCover(base + ".png"); err == nil {
		return data, nil
	}
	if s.renderCover == nil {
		return nil, ErrNoCover
	}

	select {
	case s.coverSlots <- struct{}{}:
		defer func() { <-s.coverSlots }()
	case <-s.closeCtx.Done():
		return nil, s.closeCtx.Err()
	}

	if data, err := readCachedCover(base + ".png"); err == nil {
		return data, nil
	}

	renderCtx, cancel := context.WithTimeout(s.closeCtx, coverTimeout)
	defer cancel()
	data, err := s.renderCover(renderCtx, html)
	if err != nil {
		return nil, err
	}
	if !isValidPNG(data) {
		return nil, ErrNoCover
	}

	// Write the temp file outside s.mu, then verify the run still exists under
	// s.mu before committing so a concurrent DeleteRun can never leave an orphan.
	tmp := base + ".png." + uuid.NewString() + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return data, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := os.Stat(base + ".json"); err != nil {
		_ = os.Remove(tmp)
		return nil, ErrMissing
	}
	if err := os.Rename(tmp, base+".png"); err != nil {
		_ = os.Remove(tmp)
	}
	return data, nil
}

func readCachedCover(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxCoverBytes {
		return nil, os.ErrNotExist
	}
	data, err := os.ReadFile(path)
	if err != nil || !isValidPNG(data) {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func isValidPNG(data []byte) bool {
	return len(data) > len(pngSignature) && len(data) <= maxCoverBytes && bytes.HasPrefix(data, pngSignature)
}
