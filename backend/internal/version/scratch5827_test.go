package version

import "testing"

func TestScratch5827Classify(t *testing.T) {
	for in, want := range map[int]string{-1: "neg", 0: "zero", 5: "small", 10: "large"} {
		if got := Scratch5827Classify(in); got != want {
			t.Fatalf("Scratch5827Classify(%d) = %q, want %q", in, got, want)
		}
	}
}
