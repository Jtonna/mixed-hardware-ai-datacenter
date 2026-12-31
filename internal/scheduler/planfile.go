package scheduler

// The model file of a script profile, for the model_file of its instances,
// events and request rows: the main file of the plan that runs or waits
// (script.Plan.MainFile), worked out once, when the script ran. Nothing here
// looks at a file or reads the script. Without a plan, or with a plan that
// names no file, it is "".

// modelFile is the model file the instance runs: its script's plan's, else
// its profile's. "" for a command profile.
func (in *inst) modelFile() string {
	if in.script != nil {
		return in.script.plan.MainFile
	}
	return in.prof.Model
}

// planFile is the model file of the script profile named name now: its
// instance's, else that of its queued request's plan.
func (c *schedCore) planFile(name string) string {
	if in := c.insts[name]; in != nil {
		return in.modelFile()
	}
	if e := c.entries[name]; e != nil && e.script != nil && e.script.plan != nil {
		return e.script.plan.MainFile
	}
	return ""
}

// fileOfEvents gives the events recorded since the outbox held n the model
// file of the instance they are about, which may be gone by now.
func (c *schedCore) fileOfEvents(n int, file string) {
	for i := n; i < len(c.hist); i++ {
		c.hist[i].ModelFile = file
	}
}
