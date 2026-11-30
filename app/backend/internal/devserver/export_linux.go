package devserver

import "time"

// SetDatabase replaces the PostgreSQL container of native mode, so tests of
// the process lifecycle need neither Docker nor a database.
func (s *Server) SetDatabase(database Database) { s.database = database }

// SetReadyTimeout bounds how long a start waits for the backend's
// /api/ready.
func (s *Server) SetReadyTimeout(timeout time.Duration) { s.readyTimeout = timeout }
