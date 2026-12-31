package daemon

// UpdateError identifies the failed Apply step independently of any nested
// transport, verifier or filesystem error.
type UpdateError string

// These errors classify update failures for support diagnostics.
const (
	ErrUpdateOrigin    UpdateError = "origin"
	ErrUpdateVersion   UpdateError = "version check"
	ErrUpdateSignature UpdateError = "signature verification"
	ErrUpdateChecksum  UpdateError = "sha256 mismatch"
	ErrUpdateStorage   UpdateError = "storage"
	ErrUpdateDownload  UpdateError = "download"
)

func (e UpdateError) Error() string { return string(e) }
