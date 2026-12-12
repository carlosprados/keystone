package validate

import "testing"

func TestFileURIPath(t *testing.T) {
	for uri, want := range map[string]struct {
		path   string
		ok     bool
		failed bool
	}{
		"https://hub/a.tgz":            {"", false, false},
		"/opt/a.tgz":                   {"", false, false},
		"file:///media/usb/a.tgz":      {"/media/usb/a.tgz", true, false},
		"FILE:///media/usb/a.tgz":      {"/media/usb/a.tgz", true, false},
		"file:///media/usb/a%20b.tgz":  {"/media/usb/a b.tgz", true, false},
		"file://server/share/a.tgz":    {"", true, true},
		"file://localhost/a.tgz":       {"", true, true},
		"file:a.tgz":                   {"", true, true},
		"file:///media/../etc/shadow":  {"", true, true},
		"file:///media//usb/a.tgz":     {"", true, true},
		"file:///media/usb/":           {"", true, true},
		"file:///media/usb/a.tgz?x=1":  {"", true, true},
		"file:///media/usb/a.tgz#frag": {"", true, true},
	} {
		path, ok, err := FileURIPath(uri)
		if path != want.path || ok != want.ok || (err != nil) != want.failed {
			t.Errorf("%s: got (%q, %v, %v), want (%q, %v, failed=%v)", uri, path, ok, err, want.path, want.ok, want.failed)
		}
	}
}
