package daemon

import (
	"encoding/json/jsontext"
	"slices"
	"strings"
	"testing"
)

func TestMixedEditReusesValidatedInventory(t *testing.T) {
	f := newSyncFixture("d2r")
	f.event(t)
	f.persist(t, 0, true)
	inventory := f.d.convertedSections["inventory"].section
	f.edit("B")
	f.event(t)
	p := f.persist(t, 1, true)
	if inventory == nil || f.d.convertedSections["inventory"].section != inventory {
		t.Fatal("unchanged inventory was converted again")
	}
	if len(p.Sections) != 2 || !slices.Equal(p.AllSectionNames, []string{"inventory", "overview"}) ||
		p.Sections[0].Data.Fields["count"].GetNumberValue() != 1 || p.Sections[1].Data.Fields["value"].GetStringValue() != "B" {
		t.Fatal("mixed edit did not deliver a complete, current snapshot")
	}

	// The changed section alone fits exactly. The cached inventory must
	// still count against the aggregate limit.
	f.edit("C")
	f.runner.results[f.game].Sections["overview"] = Section{
		Data: jsontext.Value(`{"v":"` + strings.Repeat("x", maxSnapshotData-len(`{"v":""}`)) + `"}`),
	}
	f.event(t)
	if countEventType(f.ws, "pushSave") != 2 || f.d.Status().Delivery.Failed != 1 {
		t.Fatal("cached data bypassed the snapshot limit")
	}
}
