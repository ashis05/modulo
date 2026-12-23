package contracts

// Docker labels use one family, "modulo." (LabelProject, LabelApp, ...). They are
// for reconcile and cleanup only; routes never come from labels.
const LabelFamily = "modulo."

// Other label keys, next to LabelProject, LabelApp, LabelDeployment (jobs.go),
// LabelDatabase, LabelKind, LabelDbq (databases.go) and LabelDump (backups.go).
const (
	LabelRole  = "modulo.role"
	LabelProbe = "modulo.probe"
	// LabelRelease marks a release-command container: value "1". It
	// carries the app's labels too, so it is the label that tells it from the app.
	LabelRelease = "modulo.release"
)

// Labels is the label set of an app container or project network. deployment
// may be empty (a network has none).
func Labels(project, app, deployment string) map[string]string {
	m := map[string]string{LabelProject: project}
	if app != "" {
		m[LabelApp] = app
	}
	if deployment != "" {
		m[LabelDeployment] = deployment
	}
	return m
}

// LabelValue reads one label and reports whether it is set.
func LabelValue(labels map[string]string, key string) (string, bool) {
	v, has := labels[key]
	return v, has
}

// HasLabel reports whether the label is set.
func HasLabel(labels map[string]string, key string) bool {
	_, ok := labels[key]
	return ok
}

// LabelValueOf is LabelValue without the presence flag ("" when absent).
func LabelValueOf(labels map[string]string, key string) string {
	return labels[key]
}
