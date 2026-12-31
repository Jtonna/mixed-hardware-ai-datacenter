package placer

// Estimated is a need with the default 5% margin; EstimatedMargin one with a
// margin in thousandths.
func Estimated(mib int) Need { return EstimatedMargin(mib, 50) }

func EstimatedMargin(mib, permille int) Need { return Need{MiB: mib, MarginPermille: max(permille, 0)} }
