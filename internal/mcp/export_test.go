package mcp

import "time"

// SetNow replaces the clock, for a test that moves time itself.
func (a *TokenAuth) SetNow(now func() time.Time) { a.now = now }
