package enginestore

// digestOf is p's BuildDigest.
func (d *Dir) digestOf(p Package) string { return BuildDigest(p) }
