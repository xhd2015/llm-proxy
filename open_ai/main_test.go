package openai

import (
	"os"
	"testing"
)

// TestMain points the default listing cache at a throwaway directory for the
// whole binary.
//
// The handler resolves DefaultListingCacheDir when it is constructed, so any test
// that builds a dynamic handler would otherwise read and write the operator's
// real cache: one test's rows would seed the next test's routes, and a probe
// failure in a test could install a listing that a later run believed was real.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "llm-proxy-listing-cache-*")
	if err == nil {
		listingCacheRoot = dir
	}
	code := m.Run()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}
