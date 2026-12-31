// Package installer coordinates the per-user Windows setup executable.
package installer

import "errors"

// Registration describes the installed product after validation against
// the incoming package. "current" requires both release identifiers.
type Registration struct {
	Kind     string `json:"kind"`
	Product  string `json:"product"`
	Package  string `json:"package"`
	Next     string `json:"next"`
	Filename string `json:"filename"`
	Digest   string `json:"digest"`
	Version  string `json:"version"`
}

// Upgrade permits a single conversion followed by normal setup or repair.
func Upgrade(read func() (Registration, error), run func(string, Registration) error) error {
	before, err := read()
	if err != nil {
		return err
	}
	if before.Kind == "legacy" {
		if before.Next == "" || before.Next == before.Package {
			return errors.New("invalid maintenance update")
		}
		if err = run("convert", before); err != nil {
			return err
		}
		after, readErr := read()
		if readErr != nil || after.Kind != "scoped" || after.Product != before.Product || after.Package != before.Next {
			return errors.New("could not confirm updated maintenance package")
		}
		before = after
	}
	action := "install"
	switch before.Kind {
	case "absent", "scoped":
	case "current":
		action = "repair"
	default:
		return errors.New("unrecognized installation")
	}
	if err = run(action, before); err != nil {
		return err
	}
	after, err := read()
	if err != nil || after.Kind != "current" {
		return errors.New("could not confirm installed product")
	}
	return nil
}

// Maintenance matches the incoming operation against the sole actual
// registration. No direct request may run the legacy removal actions.
func (r Registration) Maintenance(product, version, detected string, installed, remove bool) string {
	switch {
	case installed:
		if detected != "" || r.Kind != "scoped" || r.Product != product || r.Version != version {
			return ""
		}
		if remove {
			return "remove"
		}
		return "repair"
	case remove:
		return ""
	case detected != "":
		if r.Kind == "scoped" && r.Product == detected && product != r.Product {
			return "install"
		}
	case r.Kind == "absent":
		return "install"
	}
	return ""
}
