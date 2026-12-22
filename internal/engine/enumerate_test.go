package engine

// enumerate runs the enumeration the scan and the read-only plan pass drive
// (enumerateOrdered, over the listings a pass holds) and collects it: every source in
// hand-out order, and the set of directories it listed. It never stops the enumeration.
func (e *Engine) enumerate() ([]string, map[string]bool) {
	var files []string
	observed := e.enumerateOrdered(e.passListings(), sink{
		offer: func(p string) bool { files = append(files, p); return true },
	})
	return files, observed
}
