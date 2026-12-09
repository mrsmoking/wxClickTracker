package spool

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func readAll(t *testing.T, path string) []string {
	t.Helper()
	r, err := OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	var out []string
	for {
		l, ok, err := r.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return out
		}
		out = append(out, string(l))
	}
}

// drain reads and removes every segment, returning all lines in order.
func drain(t *testing.T, s *Spool) []string {
	t.Helper()
	var out []string
	for {
		p, ok, err := s.Oldest()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return out
		}
		out = append(out, readAll(t, p)...)
		if err := s.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWriteSealReadRemove(t *testing.T) {
	s, err := Open(t.TempDir(), 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if s.Pending() {
		t.Fatal("new spool pending")
	}
	if err := s.Write([]byte(`{"a":1}`), []byte(`{"a":2}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Write([]byte(`{"a":3}`)); err != nil {
		t.Fatal(err)
	}
	if !s.Pending() || s.Bytes() != 24 {
		t.Fatalf("pending=%v bytes=%d", s.Pending(), s.Bytes())
	}
	got := drain(t, s)
	if strings.Join(got, ",") != `{"a":1},{"a":2},{"a":3}` {
		t.Fatalf("got %v", got)
	}
	if s.Pending() || s.Bytes() != 0 {
		t.Fatalf("after drain pending=%v bytes=%d", s.Pending(), s.Bytes())
	}
}

func TestSegmentRotationKeepsOrder(t *testing.T) {
	s, _ := Open(t.TempDir(), 1<<20, 30) // ~3 lines per segment
	var want []string
	for i := range 10 {
		line := fmt.Sprintf(`{"n":%03d}`, i)
		want = append(want, line)
		if err := s.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.sealed) < 3 {
		t.Fatalf("expected rotation, got %d sealed", len(s.sealed))
	}
	if got := drain(t, s); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order broken:\n got %v\nwant %v", got, want)
	}
}

func TestFull(t *testing.T) {
	s, _ := Open(t.TempDir(), 20, 1<<20)
	if err := s.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if err := s.Write([]byte("0123456789")); !errors.Is(err, ErrFull) {
		t.Fatalf("err = %v, want ErrFull", err)
	}
	drain(t, s)
	if err := s.Write([]byte("0123456789")); err != nil {
		t.Fatalf("space not reclaimed after remove: %v", err)
	}
}

func TestRecoverAfterCrash(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir, 1<<20, 1<<20)
	_ = s.Write([]byte(`{"a":1}`))
	_ = s.Close()
	s2, _ := Open(dir, 1<<20, 1<<20)
	_ = s2.Write([]byte(`{"a":2}`))
	// Simulate a crash: active segment left as .open with a torn last line.
	_, _ = s2.f.Write([]byte(`{"a":3`))
	_ = s2.f.Close()

	s3, err := Open(dir, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*.open"))
	if len(matches) != 0 {
		t.Fatalf("open segments not recovered: %v", matches)
	}
	got := drain(t, s3)
	// The torn line is returned as-is; the publisher drops undecodable lines.
	if strings.Join(got, ",") != `{"a":1},{"a":2},{"a":3` {
		t.Fatalf("got %v", got)
	}
}

func TestEmptyFilesAndForeignFilesIgnored(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "seg-00000000000000000001-000001.jsonl"), nil, 0o640)
	_ = os.WriteFile(filepath.Join(dir, "README"), []byte("x"), 0o640)
	s, err := Open(dir, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if s.Pending() {
		t.Fatal("empty segment counted as pending")
	}
}

func TestConcurrentWriters(t *testing.T) {
	s, _ := Open(t.TempDir(), 1<<24, 4096)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				_ = s.Write([]byte(fmt.Sprintf(`{"w":%d,"i":%d}`, w, i)))
			}
		}()
	}
	wg.Wait()
	got := drain(t, s)
	if len(got) != 1600 {
		t.Fatalf("got %d lines, want 1600", len(got))
	}
	seen := map[string]bool{}
	for _, l := range got {
		if !strings.HasPrefix(l, `{"w":`) || !strings.HasSuffix(l, "}") || seen[l] {
			t.Fatalf("corrupt or duplicate line %q", l)
		}
		seen[l] = true
	}
}
