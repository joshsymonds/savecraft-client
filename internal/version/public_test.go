package version

import "testing"

func TestPublicRelease(t *testing.T) {
	for _, v := range []string{"1", "0.0.0.202612312359599999", "123456789012345678.1234567890123"} {
		if !Public(v) {
			t.Error(v)
		}
	}
	for _, v := range []string{"", "dev", "0.0.0-dev.55.aaaa", "1\n", "-1", "1.", ".1", "1..1", "01+test", "１.２",
		"1234567890123456789", "123456789012345678.12345678901234"} {
		if Public(v) {
			t.Error(v)
		}
	}
}
