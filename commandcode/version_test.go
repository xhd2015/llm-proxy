package commandcode

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestVersionSourceExplicitWinsAndSkipsProbe(t *testing.T) {
	called := false
	source := NewVersionSource("1.93.6")
	source.Run = func(context.Context, string) (string, error) {
		called = true
		return "0.0.1", nil
	}
	if got := source.Version(context.Background()); got != "1.93.6" {
		t.Fatalf("version = %q", got)
	}
	if called {
		t.Fatal("explicit version ran the CLI")
	}
}

func TestVersionSourceDetectsCachesAndInvalidates(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	calls := 0
	source := NewVersionSource("")
	source.CommandPath = "cmd"
	source.Now = func() time.Time { return now }
	source.Run = func(context.Context, string) (string, error) {
		calls++
		return "1.93.6", nil
	}
	if got := source.Version(context.Background()); got != "1.93.6" {
		t.Fatalf("version = %q", got)
	}
	if got := source.Version(context.Background()); got != "1.93.6" || calls != 1 {
		t.Fatalf("cached version = %q calls=%d", got, calls)
	}
	source.Invalidate()
	if got := source.Version(context.Background()); got != "1.93.6" || calls != 2 {
		t.Fatalf("post-invalidate version = %q calls=%d", got, calls)
	}
}

func TestVersionSourceFallsBack(t *testing.T) {
	source := NewVersionSource("")
	source.Run = func(context.Context, string) (string, error) { return "", errors.New("missing") }
	if got := source.Version(context.Background()); got != DefaultVersion {
		t.Fatalf("fallback = %q", got)
	}
}

func TestParseCLIVersion(t *testing.T) {
	if got := ParseCLIVersion("1.93.6\n"); got != "1.93.6" {
		t.Fatalf("parsed = %q", got)
	}
	if got := ParseCLIVersion("not a version"); got != DefaultVersion {
		t.Fatalf("invalid parsed = %q", got)
	}
}

func TestAccountPoolDefaultsEmptyVersion(t *testing.T) {
	pool, err := NewAccountPool([]AccountConfig{{Name: "a", Home: "/tmp/a"}}, PoolOptions{DisableRefresh: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if got := pool.Version(context.Background()); got == "" {
		t.Fatal("empty version reached the pool")
	}
}
