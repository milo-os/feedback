package fakegithub

import (
	"os"
	"testing"
)

// TestE2ESeed loads the seed the e2e cluster starts the fake with.
func TestE2ESeed(t *testing.T) {
	raw, err := os.ReadFile("../../config/overlays/e2e/fake-github-seed.yaml")
	if err != nil {
		t.Fatal(err)
	}
	seed, err := ParseSeed(raw)
	if err != nil {
		t.Fatalf("ParseSeed: %v", err)
	}
	s := New(Options{})
	defer s.Close()
	if err := s.Apply(seed); err != nil {
		t.Fatalf("Apply: %v", err)
	}
}
