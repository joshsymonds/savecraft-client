package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/plugins/satisfactory/sav"
)

// parseFixtureSections runs the full pipeline (Open -> Extract -> sections)
// exactly as main() does.
func parseFixtureSections(t *testing.T, name string) *saveState {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s not present (gitignored fixture)", name)
	}
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	defer f.Close()

	header, body, err := sav.Open(f)
	if err != nil {
		t.Fatalf("sav.Open(%s): %v", name, err)
	}
	state := newSaveState(header)
	if err := sav.Extract(header, body, state.want, state.collect); err != nil {
		t.Fatalf("Extract(%s): %v", name, err)
	}
	state.resolve()
	return state
}

// Ground truth probed from the fixtures: despite the name, early_game.sav is
// a creative-mode tier-9 save (space elevator built, active milestone 8-2).
func TestGoldenSectionsEarlyGame(t *testing.T) {
	state := parseFixtureSections(t, "early_game.sav")

	prog := state.buildProgressionSection()
	if prog["currentTier"] != 9 {
		t.Errorf("currentTier = %v, want 9", prog["currentTier"])
	}
	if prog["spaceElevatorBuilt"] != true {
		t.Errorf("spaceElevatorBuilt = %v, want true", prog["spaceElevatorBuilt"])
	}
	if prog["spaceElevatorPhase"] != 4 {
		t.Errorf("spaceElevatorPhase = %v, want 4", prog["spaceElevatorPhase"])
	}
	if prog["activeMilestone"] != "Advanced Aluminum Production" {
		t.Errorf("activeMilestone = %v, want Advanced Aluminum Production", prog["activeMilestone"])
	}
	if prog["mamResearchCompleted"] != 37 {
		t.Errorf("mamResearchCompleted = %v, want 37", prog["mamResearchCompleted"])
	}
	if prog["shopPurchases"] != 47 {
		t.Errorf("shopPurchases = %v, want 47", prog["shopPurchases"])
	}

	player := state.buildPlayerSection()
	inv, _ := player["inventory"].(map[string]any)
	items, _ := inv["items"].([]map[string]any)
	if len(items) != 37 {
		t.Errorf("inventory items = %d, want 37", len(items))
	}
	equipment, _ := player["equipment"].(map[string]any)
	if equipment["BodySlot"] != "Hazmat Suit" {
		t.Errorf("BodySlot = %v, want Hazmat Suit", equipment["BodySlot"])
	}

	summary := state.buildSummary()
	if summary != "Release, Tier 9, 6.0 hours played (creative)" {
		t.Errorf("summary = %q", summary)
	}
}

func TestGoldenSectionsCurrent12(t *testing.T) {
	state := parseFixtureSections(t, "current_1_2.sav")

	prog := state.buildProgressionSection()
	// Highest purchased milestone is authoritatively Tier 5 (Logistics Mk.4,
	// Jetpack et al.); the class-name numbers reach "6-2" but those are Tier 5
	// milestones, so the true HUB tier is 5, not 6.
	if prog["currentTier"] != 5 {
		t.Errorf("currentTier = %v, want 5", prog["currentTier"])
	}
	if prog["spaceElevatorPhase"] != 3 {
		t.Errorf("spaceElevatorPhase = %v, want 3", prog["spaceElevatorPhase"])
	}
	alts, _ := prog["alternateRecipes"].(map[string]any)
	if alts["count"] != 68 {
		t.Errorf("alternate recipes = %v, want 68", alts["count"])
	}
	if prog["mamResearchCompleted"] != 108 {
		t.Errorf("mamResearchCompleted = %v, want 108", prog["mamResearchCompleted"])
	}

	player := state.buildPlayerSection()
	inv, _ := player["inventory"].(map[string]any)
	items, _ := inv["items"].([]map[string]any)
	if len(items) != 30 {
		t.Errorf("inventory items = %d, want 30", len(items))
	}

	// This session was created with non-default 1.2 Game Modes (probed).
	gm, _ := state.buildOverviewSection()["gameMode"].(map[string]any)
	if gm == nil {
		t.Fatal("gameMode missing from current_1_2 overview")
	}
	if gm["partsCostMultiplier"] != 0.75 || gm["energyCostMultiplier"] != 0.5 ||
		gm["spacePartsCostMultiplier"] != 0.75 {
		t.Errorf("multipliers = %v", gm)
	}
	if gm["nodeRandomization"] != "NRM_Strict" || gm["nodePurity"] != "NPS_Increase" {
		t.Errorf("node settings = %v", gm)
	}
	if gm["nodeRandomizationSeed"] != int64(1231861653) {
		t.Errorf("seed = %v (%T)", gm["nodeRandomizationSeed"], gm["nodeRandomizationSeed"])
	}
	if gm["cheatNoPower"] != true || gm["cheatNoFuel"] != true {
		t.Errorf("cheats = %v", gm)
	}
	if gm["startingTier"] != int64(6) || gm["noUnlockCost"] != true ||
		gm["unlockInstantAltRecipes"] != true {
		t.Errorf("game rules = %v", gm)
	}
}

// Megafactory factory sections, pinned from a probed run: 3,622
// manufacturers across 146 recipe/clock groups, 621 extractors, 81 power
// circuits, 384 coal generators.
func TestGoldenFactorySectionsMegafactory(t *testing.T) {
	state := parseFixtureSections(t, "megafactory.sav")

	// Vanilla session: no Game Mode properties serialized, no gameMode key.
	if _, ok := state.buildOverviewSection()["gameMode"]; ok {
		t.Error("megafactory (vanilla) should have no gameMode key")
	}

	machines := state.buildMachinesSection()
	if machines["totalManufacturers"] != 3622 {
		t.Errorf("totalManufacturers = %v, want 3622", machines["totalManufacturers"])
	}
	if machines["totalExtractors"] != 621 {
		t.Errorf("totalExtractors = %v, want 621", machines["totalExtractors"])
	}

	prod := state.buildProductionSection()
	recipes, _ := prod["byRecipe"].([]map[string]any)
	if len(recipes) != 96 {
		t.Errorf("byRecipe = %d entries, want 96", len(recipes))
	}
	if recipes[0]["recipe"] != "Alternate: Pure Aluminum Ingot" || recipes[0]["machines"] != 257 {
		t.Errorf(
			"top recipe = %v %v, want Alternate: Pure Aluminum Ingot x257",
			recipes[0]["recipe"],
			recipes[0]["machines"],
		)
	}

	power := state.buildPowerSection()
	if power["circuits"] != 81 {
		t.Errorf("circuits = %v, want 81", power["circuits"])
	}
	generators, _ := power["generators"].([]map[string]any)
	if len(generators) == 0 || generators[0]["building"] != "Coal-Powered Generator" ||
		generators[0]["count"] != 384 {
		t.Errorf("top generators = %v, want 384 coal", generators[0])
	}
	// Measured productivity comes from the save's rolling window — sanity
	// band, not exact, in case of float drift across architectures.
	if pct, ok := generators[0]["measuredProductivityPct"].(float64); !ok || pct < 80 || pct > 90 {
		t.Errorf("coal productivity = %v, want ~83", generators[0]["measuredProductivityPct"])
	}
}

// Storage/logistics/resource_nodes pinned from a probed megafactory run:
// 452 containers, 14.6M nitrogen gas in storage, 96 depot items, 64 trains
// with player-named stations decoded from TextProperties.
func TestGoldenLogisticsSectionsMegafactory(t *testing.T) {
	state := parseFixtureSections(t, "megafactory.sav")

	storage := state.buildStorageSection()
	containers, _ := storage["containers"].(map[string]int)
	if containers["Storage Container Mk2"] != 396 || containers["Storage Container Mk1"] != 56 {
		t.Errorf("containers = %v, want 396 Mk2 + 56 Mk1", containers)
	}
	items, _ := storage["itemsInStorage"].([]map[string]any)
	if len(items) != 93 {
		t.Errorf("itemsInStorage = %d entries, want 93", len(items))
	}
	if len(items) > 0 &&
		(items[0]["name"] != "Nitrogen Gas" || items[0]["count"] != int64(14604451)) {
		t.Errorf(
			"top stored item = %v %v, want Nitrogen Gas x14604451",
			items[0]["name"],
			items[0]["count"],
		)
	}
	depot, _ := storage["dimensionalDepot"].(map[string]any)
	depotItems, _ := depot["items"].([]map[string]any)
	if len(depotItems) != 96 {
		t.Errorf("depot items = %d, want 96", len(depotItems))
	}

	logistics := state.buildLogisticsSection()
	trains, _ := logistics["trains"].(map[string]any)
	if trains["trains"] != 64 || trains["locomotives"] != 91 || trains["freightWagons"] != 259 {
		t.Errorf("trains = %v, want 64/91/259", trains)
	}
	if trains["stations"] != 82 || trains["timetables"] != 64 {
		t.Errorf(
			"stations = %v timetables = %v, want 82/64",
			trains["stations"],
			trains["timetables"],
		)
	}
	stationNames, _ := trains["stationNames"].([]string)
	if len(stationNames) != 82 || stationNames[0] != "Air-Liquide Eneco Exp" {
		t.Errorf("stationNames = %d first %q, want 82 starting with Air-Liquide Eneco Exp",
			len(stationNames), first(stationNames))
	}
	drones, _ := logistics["drones"].(map[string]any)
	droneNames, _ := drones["stationNames"].([]string)
	if drones["drones"] != 12 || len(droneNames) != 13 {
		t.Errorf("drones = %v with %d stations, want 12/13", drones["drones"], len(droneNames))
	}

	// 621 extractors occupy 176 distinct sources: 451 water pumps share
	// water volumes, miners sit one-per-node.
	nodes := state.buildResourceNodesSection()
	if nodes["occupiedNodes"] != 176 {
		t.Errorf("occupiedNodes = %v, want 176", nodes["occupiedNodes"])
	}
}

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// The whole result line must stay under the daemon's 2MB cap even for a
// megafactory.
func TestGoldenResultSizeMegafactory(t *testing.T) {
	state := parseFixtureSections(t, "megafactory.sav")

	encoded, err := json.Marshal(state.buildResult())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const sizeCap = 2 << 20
	if len(encoded) >= sizeCap {
		t.Errorf("result line = %d bytes, must stay under %d", len(encoded), sizeCap)
	}
	t.Logf("megafactory result line: %dKB", len(encoded)>>10)
}

func TestFixtureSectionSizeBudget(t *testing.T) {
	rawExceptions, err := os.ReadFile("../../../scripts/section-size-exceptions.json")
	if err != nil {
		t.Fatalf("read section-size exceptions: %v", err)
	}
	type exceptionEntry struct {
		Game    string `json:"game"`
		Section string `json:"section"`
	}
	var exceptionEntries []exceptionEntry
	decoder := json.NewDecoder(bytes.NewReader(rawExceptions))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&exceptionEntries); err != nil {
		t.Fatalf("parse section-size exceptions: %v", err)
	}
	wantExceptions := []exceptionEntry{
		{Game: "stellaris", Section: "species"},
		{Game: "satisfactory", Section: "production_lines"},
	}
	if !reflect.DeepEqual(exceptionEntries, wantExceptions) {
		t.Fatalf("section-size exceptions = %#v, want exactly %#v", exceptionEntries, wantExceptions)
	}
	exceptions := make(map[string]bool, len(exceptionEntries))
	for _, entry := range exceptionEntries {
		exceptions[entry.Game+"/"+entry.Section] = true
	}
	for _, fixture := range []string{"early_game.sav", "current_1_2.sav", "megafactory.sav", "current_sv60.sav"} {
		t.Run(fixture, func(t *testing.T) {
			state := parseFixtureSections(t, fixture)
			originals := map[string]map[string]any{
				"machines":           state.buildMachinesSection(),
				"storage":            state.buildStorageSection(),
				"geography":          state.buildGeographySection(),
				"flow_balance":       state.buildFlowBalanceSection(),
				"production_summary": state.buildProductionSection(),
			}
			sections := state.buildResult()["sections"].(map[string]any)
			for name, raw := range sections {
				data := raw.(map[string]any)["data"]
				encoded, err := json.Marshal(data)
				if err != nil {
					t.Fatalf("marshal satisfactory/%s data: %v", name, err)
				}
				if exceptions["satisfactory/"+name] {
					t.Logf("section-size exception satisfactory/%s: %d bytes", name, len(encoded))
				} else if len(encoded) > RESULT_UNIT_BYTES {
					t.Errorf(
						"satisfactory/%s section data = %d bytes, exceeds RESULT_UNIT_BYTES = %d",
						name,
						len(encoded),
						RESULT_UNIT_BYTES,
					)
				}
			}
			for name, original := range originals {
				reassembled := reassembleResultSection(t, sections, name)
				if !reflect.DeepEqual(reassembled, original) {
					t.Errorf("%s reassembly differs from original", name)
				}
				encoded, err := json.Marshal(original)
				if err != nil {
					t.Fatalf("marshal original %s: %v", name, err)
				}
				_, single := sections[name]
				if (len(encoded) <= RESULT_UNIT_BYTES) != single {
					t.Errorf("%s single section = %v, original size = %d", name, single, len(encoded))
				}
			}
		})
	}
}

func TestOversizedResultSectionsSplitAndReassemble(t *testing.T) {
	const rowCount = 400
	rows := func(name string, count int) []map[string]any {
		items := make([]map[string]any, count)
		name = strings.Repeat(name, 8)
		for i := range items {
			items[i] = map[string]any{"name": name, "count": i}
		}
		return items
	}
	bases := func() []map[string]any {
		return []map[string]any{
			{"base": "West", "items": rows("item", rowCount), "itemsOmitted": 12},
			{"base": "West", "items": rows("item", rowCount)[1:]},
			{"base": "East", "items": rows("item", 1)},
		}
	}
	cases := map[string]map[string]any{
		"machines":           {"totalManufacturers": rowCount, "manufacturers": rows("item", rowCount)},
		"production_summary": {"machinesWithoutRecipe": 0, "byRecipe": rows("item", rowCount)},
		"geography":          {"bases": rows("base", rowCount), "markers": rows("marker", rowCount)},
		"flow_balance":       {"bases": bases()},
		"storage": {
			"itemsInStorage":   rows("item", rowCount),
			"containers":       map[string]int{"Container": 1},
			"byBase":           bases(),
			"dimensionalDepot": map[string]any{"items": rows("item", rowCount)},
		},
	}
	for section, original := range cases {
		t.Run(section, func(t *testing.T) {
			sections := map[string]any{}
			emitBoundedSection(sections, section, "test data", original)

			if _, ok := sections[section]; ok {
				t.Fatalf("oversized %s retained unsplit section", section)
			}
			for name, raw := range sections {
				if !strings.HasPrefix(name, section+":") {
					t.Errorf("split section name %q is not self-describing", name)
				}
				encoded, err := json.Marshal(raw.(map[string]any)["data"])
				if err != nil {
					t.Fatalf("marshal %s: %v", name, err)
				}
				if len(encoded) > RESULT_UNIT_BYTES {
					t.Errorf("%s = %d bytes, exceeds %d", name, len(encoded), RESULT_UNIT_BYTES)
				}
			}
			if got := reassembleResultSection(t, sections, section); !reflect.DeepEqual(got, original) {
				t.Errorf("split %s did not reassemble exactly", section)
			}
		})
	}
}

func TestGeographyReassemblyDetectsRepeatedMarkers(t *testing.T) {
	markers := []map[string]any{{"name": "West"}, {"name": "East"}, {"name": "South"}}
	// Simulate a final page repeating the first marker instead of the last.
	// The first page still has capacity for the missing row.
	got := map[string]any{}
	mergeResultData(t, got, map[string]any{"markers": markers[:2]})
	mergeResultData(t, got, map[string]any{"markers": markers[:1]})
	if markers[2]["name"] != "South" || reflect.DeepEqual(got["markers"], markers) {
		t.Fatal("reassembly hid a repeated marker by overwriting the expected rows")
	}
}

func TestManyMapEntriesHaveBoundedFragmentCount(t *testing.T) {
	entries := make(map[string]int, maxSectionFragments*2)
	for i := 0; i < maxSectionFragments*2; i++ {
		entries[fmt.Sprintf("container-%04d-%s", i, strings.Repeat("x", RESULT_UNIT_BYTES/2))] = i
	}
	sections := map[string]any{}
	emitBoundedSection(sections, "storage", "test data", map[string]any{"containers": entries})

	if len(sections) > maxSectionFragments {
		t.Fatalf("many-key map emitted %d fragments, want at most %d", len(sections), maxSectionFragments)
	}
	if len(sections) >= len(entries) {
		t.Fatalf("many-key map emitted one fragment per entry: %d fragments", len(sections))
	}
	if got := reassembleResultSection(
		t,
		sections,
		"storage",
	); !reflect.DeepEqual(
		got,
		map[string]any{"containers": entries},
	) {
		t.Fatal("bounded map fragments did not reassemble exactly")
	}
}

func TestOversizedAtomicElementIsEmittedAndLogged(t *testing.T) {
	logFile, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatalf("create stderr capture: %v", err)
	}
	originalStderr := os.Stderr
	os.Stderr = logFile
	t.Cleanup(func() { os.Stderr = originalStderr })

	data := map[string]any{"atomic": strings.Repeat("x", RESULT_UNIT_BYTES+1)}
	sections := map[string]any{}
	emitBoundedSection(sections, "storage", "test data", data)
	if got := reassembleResultSection(t, sections, "storage"); !reflect.DeepEqual(got, data) {
		t.Fatal("oversized atomic element was not emitted")
	}
	if err := logFile.Close(); err != nil {
		t.Fatalf("close stderr capture: %v", err)
	}
	logged, err := os.ReadFile(logFile.Name())
	if err != nil {
		t.Fatalf("read stderr capture: %v", err)
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal atomic data: %v", err)
	}
	want := fmt.Sprintf("section storage atomic element is %d bytes", len(encoded))
	if !strings.Contains(string(logged), want) {
		t.Fatalf("stderr = %q, want text %q", logged, want)
	}
}

func reassembleResultSection(t *testing.T, sections map[string]any, name string) map[string]any {
	t.Helper()
	names := make([]string, 0)
	for candidate := range sections {
		if candidate == name || strings.HasPrefix(candidate, name+":") {
			names = append(names, candidate)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatalf("no sections for %s", name)
	}
	out := map[string]any{}
	for _, candidate := range names {
		data := sections[candidate].(map[string]any)["data"].(map[string]any)
		mergeResultData(t, out, data)
	}
	for _, field := range []string{"bases", "byBase"} {
		if rows, ok := out[field].([]map[string]any); ok {
			var groups []map[string]any
			for _, row := range rows {
				if offset, ok := row["itemOffset"].(int); ok && offset > 0 {
					if len(groups) == 0 {
						t.Fatal("missing initial item page")
					}
					appendItemPage(t, groups[len(groups)-1], row)
				} else {
					groups = append(groups, maps.Clone(row))
				}
			}
			for _, group := range groups {
				checkItemPages(t, group)
			}
			if len(groups) > 0 {
				out[field] = groups
			}
		}
	}
	if depot, ok := out["dimensionalDepot"].(map[string]any); ok {
		checkItemPages(t, depot)
	}
	return out
}

func appendItemPage(t *testing.T, head, page map[string]any) {
	t.Helper()
	items, ok := head["items"].([]map[string]any)
	more, moreOK := page["items"].([]map[string]any)
	if !ok || !moreOK || len(more) == 0 {
		t.Fatal("invalid item page")
	}
	if page["itemOffset"] != len(items) || page["itemListLength"] != head["itemListLength"] ||
		page["base"] != head["base"] || page["itemsOmitted"] != head["itemsOmitted"] {
		t.Fatal("discontinuous item list or changed group metadata")
	}
	head["items"] = append(items, more...)
}

func checkItemPages(t *testing.T, group map[string]any) {
	t.Helper()
	if length, ok := group["itemListLength"].(int); ok {
		items, valid := group["items"].([]map[string]any)
		if !valid || group["itemOffset"] != 0 || len(items) != length {
			t.Fatal("incomplete item list")
		}
		delete(group, "itemOffset")
		delete(group, "itemListLength")
	}
}

func mergeResultData(t *testing.T, dst, src map[string]any) {
	t.Helper()
	for key, value := range src {
		if key == "dimensionalDepot" {
			page, valid := value.(map[string]any)
			if !valid {
				t.Fatal("expected depot object")
			}
			if head, ok := dst[key].(map[string]any); ok {
				appendItemPage(t, head, page)
			} else {
				dst[key] = maps.Clone(page)
			}
			continue
		}
		if existing, ok := dst[key]; ok {
			aValue, bValue := reflect.ValueOf(existing), reflect.ValueOf(value)
			if aValue.Kind() == reflect.Map && bValue.Kind() == reflect.Map && aValue.Type() == bValue.Type() {
				merged := reflect.MakeMapWithSize(aValue.Type(), aValue.Len()+bValue.Len())
				for _, mapValue := range []reflect.Value{aValue, bValue} {
					iter := mapValue.MapRange()
					for iter.Next() {
						merged.SetMapIndex(iter.Key(), iter.Value())
					}
				}
				dst[key] = merged.Interface()
				continue
			}
			aMap, aMapOK := existing.(map[string]any)
			bMap, bMapOK := value.(map[string]any)
			if aMapOK && bMapOK {
				mergeResultData(t, aMap, bMap)
				continue
			}
			a, aOK := existing.([]map[string]any)
			b, bOK := value.([]map[string]any)
			if !aOK || !bOK {
				t.Fatalf("duplicate non-list field %s", key)
			}
			dst[key] = append(a, b...)
			continue
		}
		// Pages can be subslices of the expected data. Append only to our own copy.
		if rows, ok := value.([]map[string]any); ok {
			value = slices.Clone(rows)
		}
		dst[key] = value
	}
}

// current_sv60.sav is a real save from a later 1.2 patch (SaveVersion 60,
// build 493833) — newer than the version ceiling shipped in v1.0.0, which
// rejected it. It must parse cleanly: all sections populated, header
// reported as sv60. Tier 3 early-game factory (probed from the real save).
func TestGoldenSectionsSv60(t *testing.T) {
	state := parseFixtureSections(t, "current_sv60.sav")

	overview := state.buildOverviewSection()
	if overview["saveVersion"] != int32(60) {
		t.Errorf("saveVersion = %v, want 60", overview["saveVersion"])
	}
	if overview["gameBuild"] != int32(493833) {
		t.Errorf("gameBuild = %v, want 493833", overview["gameBuild"])
	}

	prog := state.buildProgressionSection()
	if prog["currentTier"] != 3 {
		t.Errorf("currentTier = %v, want 3", prog["currentTier"])
	}
	if prog["milestonesPurchased"] != 9 {
		t.Errorf("milestonesPurchased = %v, want 9", prog["milestonesPurchased"])
	}

	// The factory has real machines, power, and stored items — a parse that
	// silently produced empty sections (the sv60-misparse failure mode) would
	// trip these.
	power := state.buildPowerSection()
	if power["totalGenerators"] != 12 {
		t.Errorf("totalGenerators = %v, want 12", power["totalGenerators"])
	}
	storage := state.buildStorageSection()
	items, _ := storage["itemsInStorage"].([]map[string]any)
	var screwCount int64 = -1
	for _, it := range items {
		if it["name"] == "Screws" {
			screwCount, _ = it["count"].(int64)
		}
	}
	if screwCount != 7039 {
		t.Errorf("Screws count in storage = %d, want 7039", screwCount)
	}
}
