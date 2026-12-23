package contracts

import "testing"

func TestLabelsHelper(t *testing.T) {
	m := Labels("p", "a", "d")
	for _, k := range []string{"modulo.project", "modulo.app", "modulo.deployment"} {
		if m[k] == "" {
			t.Errorf("missing %s", k)
		}
	}
	if _, has := Labels("p", "", "")["modulo.app"]; has {
		t.Error("no app, no app label")
	}
}

func TestLabelValue(t *testing.T) {
	m := map[string]string{"modulo.project": "n"}
	if v, ok := LabelValue(m, LabelProject); v != "n" || !ok {
		t.Errorf("got %q,%v", v, ok)
	}
	if LabelValueOf(m, LabelApp) != "" || HasLabel(m, LabelApp) {
		t.Error("absent label")
	}
}
