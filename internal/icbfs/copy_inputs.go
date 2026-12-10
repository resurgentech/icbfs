package icbfs

// AppObjectKey is the key of app object name, checked as every app
// object call checks it: the drive's "forget this record" (T106-1c,
// MC-30) names the one row to leave Not confirmed by it.
func (f *Filesystem) AppObjectKey(name string) (string, error) { return f.appObjectKey(name) }
