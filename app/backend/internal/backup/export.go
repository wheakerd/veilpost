package backup

// SetWorkFactor replaces the scrypt work factor of new backups and the
// largest one accepted, so tests do not spend a second and 256 MiB per file.
// It returns a function that restores the previous value.
func SetWorkFactor(logN int) (restore func()) {
	previous := workFactor.Swap(int32(logN))
	return func() { workFactor.Store(previous) }
}
