package version

// Scratch5827Classify exists only on the #5827 counterexample branch. It is
// never merged; it proves CI's patch-coverage step fails on uncovered lines.
func Scratch5827Classify(n int) string {
	if n < 0 {
		return "neg"
	}
	if n == 0 {
		return "zero"
	}
	if n < 10 {
		return "small"
	}
	return "large"
}
