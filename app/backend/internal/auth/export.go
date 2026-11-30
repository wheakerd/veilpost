package auth

import "time"

// SetClock replaces the clock behind expiry and rate-limit windows. The
// server keeps time.Now; tests and tools use it to make windows
// deterministic.
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// SchemaVersion is the database version this build migrates to.
func SchemaVersion() int { return len(migrations) }

// Digest is the SHA-256 hex digest under which tokens and codes are stored.
func Digest(value string) string { return digest(value) }

// AppendMigration adds a schema step after the last one, as a later build
// would, so tests can restore backups across schema versions. It returns a
// function that removes the step again. Tests that use it must not run in
// parallel with other tests of the package.
func AppendMigration(step string) (remove func()) {
	previous := migrations
	migrations = append(append([]string{}, migrations...), step)
	return func() { migrations = previous }
}

// SetUploadLimits replaces the restore route's ciphertext limit for the
// file part and its limit for the whole request, so tests can exceed them
// without sending 64 MiB. It returns a function that restores them.
func SetUploadLimits(file, request int64) (restore func()) {
	previous := uploadLimits
	uploadLimits.file, uploadLimits.request = file, request
	return func() { uploadLimits = previous }
}

// SetKeyFault injects failures into a key switch, for tests: fault is
// called at the stages "renamed master.key.previous", "renamed master.key"
// (a failed directory sync after the rename), "commit" (COMMIT fails before
// it is sent), and "acknowledgement" (COMMIT succeeded but its answer was
// lost). A non-nil result fails that stage. nil removes it.
func SetKeyFault(fault func(stage string) error) (restore func()) {
	previous := keyFault
	keyFault = fault
	return func() { keyFault = previous }
}

// SetExportBudget replaces the byte budget of a backup's table data, so
// tests can exceed it with a small database. It returns a function that
// restores it.
func SetExportBudget(bytes int) (restore func()) {
	previous := exportBudget
	exportBudget = bytes
	return func() { exportBudget = previous }
}
