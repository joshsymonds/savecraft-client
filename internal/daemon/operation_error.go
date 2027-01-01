package daemon

// operationError preserves the cause for errors.Is and errors.As without
// formatting untrusted text before it reaches the diagnostic handler.
type operationError struct {
	operation string
	cause     error
}

func (e *operationError) Error() string { return e.operation }
func (e *operationError) Unwrap() error { return e.cause }
