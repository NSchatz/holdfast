package engine

// HealthSources hands every source a scan would offer to offer, in the enumeration's own
// order, for the library health sweep (docs/design/health-sweep.md#health-sweep). It stops
// when stop returns true or offer returns false.
//
// It is the SAME traversal a scan streams - the coverage set, the path filters, the
// retention area, the work-in-progress names and the record-based hold-backs all apply -
// so a sweep reads exactly the set the pipeline would be offered and nothing else. It
// lists every directory itself and never takes the startup walk's carried listings, which
// belong to the first scan.
//
// away is each place whose storage was away as a directory on it was listed: what such a
// listing leaves out is not known to be gone. It is asked directory by directory, because a
// sweep decodes for hours between the first listing and the last.
func (e *Engine) HealthSources(stop func() bool, offer func(path string) bool) (away []string) {
	seen := map[string]bool{}
	e.enumerateStream(newListings(nil), sink{offer: offer, stopped: stop, looked: func(dir string) {
		if at, why := e.StorageAway(dir); why != "" && !seen[at] {
			seen[at] = true
			away = append(away, at)
		}
	}})
	return away
}

// StorageAway says where what holds dir is not the storage it was at the start, and why; why
// is "" when it is all there. It is the guard's own answer (storageGuard.check), except that
// a folder this run was never going to read is not away.
func (e *Engine) StorageAway(dir string) (at, why string) {
	at, why = e.storageGuard().check(dir)
	if why == storageUncovered || why == storageUnchecked {
		return "", ""
	}
	return at, why
}
