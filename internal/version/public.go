package version

// Public accepts only complete release metadata representable by SourceHealth.
// In particular, never extract a numeric prefix from a local or dev build.
func Public(value string) bool {
	if len(value) > 32 {
		return false
	}
	digits := 0
	for i := range len(value) {
		switch {
		case value[i] == '.' && digits > 0:
			digits = 0
		case value[i] >= '0' && value[i] <= '9' && digits < 18:
			digits++
		default:
			return false
		}
	}
	return digits > 0
}
