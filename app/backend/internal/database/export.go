package database

// OnRetry registers a function that runs before every repeated attempt of
// Retry, so tests can observe that a conflict was retried. nil removes it.
func OnRetry(observe func()) {
	if observe == nil {
		retries.Store(nil)
		return
	}
	retries.Store(&observe)
}
