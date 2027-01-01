package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"

	"github.com/joshsymonds/savecraft-client/plugins/satisfactory/sav"
)

const RESULT_UNIT_BYTES = 10_240

// Leave room for the result envelope under the daemon's 2 MiB output limit.
// A hostile save must not turn one logical section into an unbounded number of
// protocol sections even when every map key is individually large.
const maxSectionFragments = (2 << 20) / RESULT_UNIT_BYTES

// saveState accumulates the decoded objects the section builders need.
// One streaming Extract pass fills it; builders read from it afterwards.
type saveState struct {
	header *sav.Header

	gameState  *sav.ObjectData
	gameRules  *sav.ObjectData
	schematics *sav.ObjectData
	gamePhase  *sav.ObjectData
	research   *sav.ObjectData
	unlocks    *sav.ObjectData

	playerCount     int
	playerPosition  [3]float32
	playerInventory map[string]*sav.ObjectData // slot suffix -> decoded component

	manufacturers       []machineRecord
	extractors          []machineRecord
	generators          []machineRecord
	belts               []beltRecord // conveyor belts + lifts (tier, position, throughput)
	powerStorageCharges []float64
	powerCircuits       int

	// machineInventories holds factory-machine input/output inventory
	// components keyed by their instance path; resolve() joins them onto
	// the machine records after the extract pass.
	machineInventories map[string]*sav.ObjectData

	// connEdges are belt/pipe links between actors, from connection
	// components' mConnectedComponent refs; the logistics graph is built
	// from them.
	connEdges []connEdge

	// mapMarkers are player-placed named markers (geographic anchors).
	// resourceNodePos maps a resource-node actor instance to its world
	// position, for joining with the extractors that occupy them.
	mapMarkers      []mapMarker
	resourceNodePos map[string][3]float32

	containerCounts map[string]int
	storedItems     map[string]int64 // item class -> total across containers
	// containerPos maps a storage container actor instance to its world
	// position; storageInventories records each container's contents joined
	// to that container by instance prefix, so storage can be bucketed by base.
	containerPos       map[string][3]float32
	storageInventories []storageInv
	// baseIdx memoizes the shared base index (bases() builds it once); both
	// the geography and storage sections consume it so they never disagree.
	baseIdx *baseIndex
	// storageBuckets memoizes per-base storage stocks (storageBucketsByBaseID
	// builds it once); the storage and flow_balance sections both read it.
	storageBuckets    map[int]map[string]int64
	centralStorage    *sav.ObjectData
	trains            int
	locomotives       int
	wagons            int
	trainStations     int
	trainStationNames []string
	timetables        int
	timetableStops    int
	drones            int
	droneStationNames []string
	truckStations     int
	vehicleCounts     map[string]int
}

// storageInv is one storage container's resolved contents, tagged with the
// owning container's instance path so it can be joined to a position.
type storageInv struct {
	owner string
	items []invStack
}

func newSaveState(header *sav.Header) *saveState {
	return &saveState{
		header:             header,
		playerInventory:    map[string]*sav.ObjectData{},
		containerCounts:    map[string]int{},
		storedItems:        map[string]int64{},
		containerPos:       map[string][3]float32{},
		vehicleCounts:      map[string]int{},
		machineInventories: map[string]*sav.ObjectData{},
		resourceNodePos:    map[string][3]float32{},
	}
}

// bases returns the shared base index, building it once over all machines.
// Both the geography and storage sections use it so their base definitions
// (and names) always agree.
func (s *saveState) bases() baseIndex {
	if s.baseIdx == nil {
		all := make([]machineRecord, 0, len(s.manufacturers)+len(s.extractors)+len(s.generators))
		all = append(all, s.manufacturers...)
		all = append(all, s.extractors...)
		all = append(all, s.generators...)
		idx := newBaseIndex(all)
		s.baseIdx = &idx
	}
	return *s.baseIdx
}

// want selects the objects the current sections need: progression manager
// singletons, the (first) player pawn, and the player's inventory
// components. Class checks use suffixes — paths are stable, mod prefixes
// are not.
func (s *saveState) want(o sav.ObjectHeader) bool {
	switch {
	case strings.HasSuffix(o.ClassPath, ".BP_GameState_C"),
		strings.HasSuffix(o.ClassPath, ".FGGameRulesSubsystem"),
		strings.HasSuffix(o.ClassPath, ".BP_SchematicManager_C"),
		strings.HasSuffix(o.ClassPath, ".BP_GamePhaseManager_C"),
		strings.HasSuffix(o.ClassPath, ".BP_ResearchManager_C"),
		strings.HasSuffix(o.ClassPath, ".BP_UnlockSubsystem_C"),
		strings.HasSuffix(o.ClassPath, ".Char_Player_C"):
		return true
	}
	if isPlayerInventory(o) || isMachineInventory(o) {
		return true
	}
	if _, ok := isConnectionComponent(o.ClassPath); ok {
		return true
	}
	if strings.HasSuffix(o.ClassPath, ".FGPowerCircuit") {
		return true
	}
	if strings.HasSuffix(o.ClassPath, ".FGMapManager") || isResourceNode(o.ClassPath) {
		return true
	}
	if isBelt(o.ClassPath) {
		return true
	}
	return factoryKind(o.ClassPath) != "" || logisticsKind(o) != ""
}

func isPlayerInventory(o sav.ObjectHeader) bool {
	return strings.Contains(o.ClassPath, "FGInventoryComponent") &&
		strings.Contains(o.InstanceName, "Char_Player")
}

// isMachineInventory reports whether o is a factory machine's input or output
// inventory component. Manufacturers own both; extractors own an output;
// generators own a fuel input. Storage buffers (.StorageInventory) and player
// slots use different suffixes and are routed elsewhere.
func isMachineInventory(o sav.ObjectHeader) bool {
	return strings.Contains(o.ClassPath, "FGInventoryComponent") &&
		(strings.HasSuffix(o.InstanceName, ".InputInventory") ||
			strings.HasSuffix(o.InstanceName, ".OutputInventory"))
}

func (s *saveState) collect(o sav.Object) error {
	// Belt identity, tier and position are all in the actor header.
	if o.IsActor && isBelt(o.ClassPath) {
		class := o.ClassPath[strings.LastIndex(o.ClassPath, ".")+1:]
		s.belts = append(s.belts, beltRecord{
			instance:   o.InstanceName,
			class:      class,
			position:   o.Translation,
			throughput: beltThroughput[class],
		})
		return nil
	}
	od, err := sav.ParseObjectData(o)
	if err != nil {
		// A successful result replaces the complete section list. Dropping
		// an object here could delete previously saved pages.
		return fmt.Errorf("decode %s (%s): %w", o.InstanceName, o.ClassPath, err)
	}
	// The decoder can also skip a malformed value while preserving the
	// rest of the object. A skipped collection is not an empty collection.
	for _, field := range []string{"mMapMarkers", "mInventoryStacks"} {
		if reason, skipped := od.Skipped[field]; skipped {
			return fmt.Errorf("decode %s (%s) %s: %s", o.InstanceName, o.ClassPath, field, reason)
		}
	}

	if transport, ok := isConnectionComponent(o.ClassPath); ok {
		if e, ok := connEdgeFrom(o.InstanceName, od, transport); ok {
			s.connEdges = append(s.connEdges, e)
		}
		return nil
	}

	switch {
	case strings.HasSuffix(o.ClassPath, ".BP_GameState_C"):
		s.gameState = od
	case strings.HasSuffix(o.ClassPath, ".FGGameRulesSubsystem"):
		s.gameRules = od
	case strings.HasSuffix(o.ClassPath, ".BP_SchematicManager_C"):
		s.schematics = od
	case strings.HasSuffix(o.ClassPath, ".BP_GamePhaseManager_C"):
		s.gamePhase = od
	case strings.HasSuffix(o.ClassPath, ".BP_ResearchManager_C"):
		s.research = od
	case strings.HasSuffix(o.ClassPath, ".BP_UnlockSubsystem_C"):
		s.unlocks = od
	case strings.HasSuffix(o.ClassPath, ".Char_Player_C"):
		if s.playerCount == 0 {
			s.playerPosition = o.Translation
		}
		s.playerCount++
	case strings.HasSuffix(o.ClassPath, ".FGPowerCircuit"):
		s.powerCircuits++
	case strings.HasSuffix(o.ClassPath, ".FGMapManager"):
		s.mapMarkers = parseMapMarkers(od)
	case isResourceNode(o.ClassPath):
		s.resourceNodePos[o.InstanceName] = o.Translation
	case isMachineInventory(o.ObjectHeader):
		s.machineInventories[o.InstanceName] = od
	case factoryKind(o.ClassPath) != "":
		s.collectFactory(factoryKind(o.ClassPath), o, od)
	case logisticsKind(o.ObjectHeader) != "":
		s.collectLogistics(logisticsKind(o.ObjectHeader), o, od)
	default: // player inventory component
		slot := o.InstanceName[strings.LastIndex(o.InstanceName, ".")+1:]
		// Multiplayer: keep the first (host) player's components only.
		if _, exists := s.playerInventory[slot]; !exists {
			s.playerInventory[slot] = od
		}
	}
	return nil
}

// prop fetches a property from a possibly-nil ObjectData.
func prop[T any](od *sav.ObjectData, name string) (T, bool) {
	var zero T
	if od == nil {
		return zero, false
	}
	v, ok := od.Properties[name].(T)
	if !ok {
		return zero, false
	}
	return v, true
}

// schematicGroups buckets purchased schematics by their path taxonomy.
type schematicGroups struct {
	milestones []string // class paths under /Schematics/Progression/
	mam        int
	shop       int
	alternates []string // class paths under /Schematics/Alternate/
	other      int
}

func (s *saveState) groupSchematics() schematicGroups {
	var g schematicGroups
	purchased, _ := prop[[]any](s.schematics, "mPurchasedSchematics")
	for _, raw := range purchased {
		ref, ok := raw.(sav.ObjectRef)
		if !ok {
			continue
		}
		switch {
		case strings.Contains(ref.Path, "/Schematics/Progression/"):
			g.milestones = append(g.milestones, ref.Path)
		case strings.Contains(ref.Path, "/Schematics/Research/"):
			g.mam++
		case strings.Contains(ref.Path, "/Schematics/ResourceSink/"):
			g.shop++
		case strings.Contains(ref.Path, "/Schematics/Alternate/"):
			g.alternates = append(g.alternates, ref.Path)
		default:
			g.other++
		}
	}
	return g
}

// currentTier is the highest tier among purchased milestones.
func (g schematicGroups) currentTier() int {
	tier := 0
	for _, m := range g.milestones {
		if t := milestoneTier(m); t > tier {
			tier = t
		}
	}
	return tier
}

func (s *saveState) buildProgressionSection() map[string]any {
	groups := s.groupSchematics()

	perTier := map[int]int{}
	tiers := make([]int, 0, 10)
	for _, m := range groups.milestones {
		if t := milestoneTier(m); t > 0 {
			if perTier[t] == 0 {
				tiers = append(tiers, t)
			}
			perTier[t]++
		}
	}
	sort.Ints(tiers)
	tierCounts := make([]map[string]any, 0, len(tiers))
	for _, tier := range tiers {
		tierCounts = append(
			tierCounts,
			map[string]any{"tier": tier, "milestonesPurchased": perTier[tier]},
		)
	}

	alternates := make([]string, 0, len(groups.alternates))
	alternateClasses := make([]string, 0, len(groups.alternates))
	for _, a := range groups.alternates {
		alternates = append(alternates, displayName(a))
		alternateClasses = append(alternateClasses, a[strings.LastIndex(a, ".")+1:])
	}
	sort.Strings(alternates)
	sort.Strings(alternateClasses)

	milestoneClasses := make([]string, 0, len(groups.milestones))
	for _, m := range groups.milestones {
		milestoneClasses = append(milestoneClasses, m[strings.LastIndex(m, ".")+1:])
	}
	sort.Strings(milestoneClasses)

	data := map[string]any{
		"currentTier":          groups.currentTier(),
		"milestonesPurchased":  len(groups.milestones),
		"milestoneClassNames":  milestoneClasses,
		"milestonesPerTier":    tierCounts,
		"mamResearchCompleted": groups.mam,
		"shopPurchases":        groups.shop,
		"alternateRecipes": map[string]any{
			"count": len(alternates),
			"names": alternates,
			// Schematic class names, for the production_planner's
			// unlocked-alternates resolution via reference data.
			"schematicClassNames": alternateClasses,
		},
	}

	if phase, ok := prop[sav.ObjectRef](s.gamePhase, "mCurrentGamePhase"); ok {
		data["spaceElevatorPhase"] = elevatorPhase(phase.Path)
	}
	if active, ok := prop[sav.ObjectRef](s.schematics, "mActiveSchematic"); ok {
		data["activeMilestone"] = displayName(active.Path)
	}
	if built, ok := prop[bool](s.gameState, "mIsSpaceElevatorBuilt"); ok {
		data["spaceElevatorBuilt"] = built
	}
	if trees, ok := prop[[]any](s.research, "mUnlockedResearchTrees"); ok {
		data["mamTreesUnlocked"] = len(trees)
	}
	if ongoing, ok := prop[[]any](s.research, "mSavedOngoingResearch"); ok && len(ongoing) > 0 {
		data["mamResearchInProgress"] = len(ongoing)
	}
	return data
}

// inventoryItems flattens an inventory component's stacks into item entries.
func inventoryItems(od *sav.ObjectData) []map[string]any {
	stacks, _ := prop[[]any](od, "mInventoryStacks")
	items := make([]map[string]any, 0, len(stacks))
	for _, raw := range stacks {
		stack, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		item, ok := stack["Item"].(sav.InventoryItem)
		if !ok || item.ItemClass == "" {
			continue
		}
		count, ok := stack["NumItems"].(int64)
		if !ok {
			count = 0
		}
		items = append(items, map[string]any{
			"name":      displayName(item.ItemClass),
			"classPath": item.ItemClass,
			"count":     count,
		})
	}
	return items
}

// inventoryStacks decodes an inventory component's non-empty slots into
// typed item/count pairs.
func inventoryStacks(od *sav.ObjectData) []invStack {
	raw, _ := prop[[]any](od, "mInventoryStacks")
	out := make([]invStack, 0, len(raw))
	for _, r := range raw {
		stack, ok := r.(map[string]any)
		if !ok {
			continue
		}
		item, ok := stack["Item"].(sav.InventoryItem)
		if !ok || item.ItemClass == "" {
			continue
		}
		count := int64(0) // absent NumItems defaults to 0.
		if c, ok := stack["NumItems"].(int64); ok {
			count = c
		}
		out = append(out, invStack{itemClass: item.ItemClass, count: count})
	}
	return out
}

// resolve joins each machine record with its input/output inventory contents,
// looked up by instance path. Idempotent: safe to call more than once.
func (s *saveState) resolve() {
	fill := func(records []machineRecord) {
		for i := range records {
			if od, ok := s.machineInventories[records[i].instance+".InputInventory"]; ok {
				records[i].inputContents = inventoryStacks(od)
			}
			if od, ok := s.machineInventories[records[i].instance+".OutputInventory"]; ok {
				records[i].outputContents = inventoryStacks(od)
			}
		}
	}
	fill(s.manufacturers)
	fill(s.extractors)
	fill(s.generators)
}

func (s *saveState) buildPlayerSection() map[string]any {
	// The player inventory components that hold worn gear.
	equipmentSlotNames := []string{"ArmSlot", "BackSlot", "BodySlot", "HeadSlot", "LegsSlot"}
	data := map[string]any{
		"playerCount": s.playerCount,
		"position": map[string]any{
			"x": s.playerPosition[0], "y": s.playerPosition[1], "z": s.playerPosition[2],
		},
	}

	if inv, ok := s.playerInventory["inventory"]; ok {
		data["inventory"] = map[string]any{"items": inventoryItems(inv)}
	}

	equipment := map[string]any{}
	for _, slot := range equipmentSlotNames {
		od, ok := s.playerInventory[slot]
		if !ok {
			continue
		}
		for _, item := range inventoryItems(od) {
			equipment[slot] = item["name"]
			break
		}
	}
	if len(equipment) > 0 {
		data["equipment"] = equipment
	}

	if slots, ok := prop[int64](s.unlocks, "mNumTotalInventorySlots"); ok {
		data["totalInventorySlots"] = slots
	}
	return data
}

func (s *saveState) buildOverviewSection() map[string]any {
	h := s.header
	data := map[string]any{
		"sessionName":     h.SessionName,
		"saveName":        h.SaveName,
		"mapName":         h.MapName,
		"playTimeSeconds": int32(h.PlayDuration.Seconds()),
		"playTimeHours":   fmt.Sprintf("%.1f", h.PlayDuration.Hours()),
		"savedAt":         h.SaveTime.Format("2006-01-02T15:04:05Z"),
		"gameBuild":       h.BuildVersion,
		"saveVersion":     h.SaveVersion,
		"creativeMode":    h.CreativeMode,
		"modded":          h.Modded,
	}
	if built, ok := prop[bool](s.gameState, "mIsSpaceElevatorBuilt"); ok {
		data["spaceElevatorBuilt"] = built
	}
	if s.playerCount > 0 {
		data["players"] = s.playerCount
	}
	if gm := s.gameModeSettings(); len(gm) > 0 {
		data["gameMode"] = gm
	}
	return data
}

// gameModeSettings reads the 1.2 Game Mode economy multipliers, node
// settings, and AGS session rules from the game state and rules subsystem.
// UE omits default-valued properties from the save, so presence implies
// non-default; an empty map means a vanilla session.
func (s *saveState) gameModeSettings() map[string]any {
	gm := map[string]any{}
	for key, name := range map[string]string{
		"partsCostMultiplier":      "mPartsCostMultiplier",
		"energyCostMultiplier":     "mEnergyCostMultiplier",
		"spacePartsCostMultiplier": "mSpacePartsCostMultiplier",
	} {
		if v, ok := prop[float64](s.gameState, name); ok {
			gm[key] = v
		}
	}
	if v, ok := prop[string](s.gameState, "mNodeRandomization"); ok {
		gm["nodeRandomization"] = enumShort(v)
	}
	if v, ok := prop[string](s.gameState, "mNodePuritySettings"); ok {
		gm["nodePurity"] = enumShort(v)
	}
	if v, ok := prop[int64](s.gameState, "mNodeRandomizationSeed"); ok {
		gm["nodeRandomizationSeed"] = v
	}
	for key, name := range map[string]string{
		"cheatNoPower": "mCheatNoPower",
		"cheatNoCost":  "mCheatNoCost",
		"cheatNoFuel":  "mCheatNoFuel",
	} {
		if v, ok := prop[bool](s.gameState, name); ok && v {
			gm[key] = true
		}
	}
	if v, ok := prop[int64](s.gameRules, "mStartingTier"); ok {
		gm["startingTier"] = v
	}
	for key, name := range map[string]string{
		"noUnlockCost":            "mNoUnlockCost",
		"unlockInstantAltRecipes": "mUnlockInstantAltRecipes",
	} {
		if v, ok := prop[bool](s.gameRules, name); ok && v {
			gm[key] = true
		}
	}
	return gm
}

// enumShort trims the UE enum type prefix: "ENodeRandomizationMode::NRM_Strict"
// → "NRM_Strict". Unknown future values pass through untouched.
func enumShort(v string) string {
	if i := strings.LastIndex(v, "::"); i >= 0 {
		return v[i+2:]
	}
	return v
}

func (s *saveState) buildSummary() string {
	summary := s.header.SessionName
	if tier := s.groupSchematics().currentTier(); tier > 0 {
		summary += fmt.Sprintf(", Tier %d", tier)
	}
	summary += fmt.Sprintf(", %.1f hours played", s.header.PlayDuration.Hours())
	if s.header.CreativeMode {
		summary += " (creative)"
	}
	if s.header.Modded {
		summary += " (modded)"
	}
	return summary
}

func (s *saveState) buildResult() map[string]any {
	sections := map[string]any{
		"game_overview": map[string]any{
			"description": "Save metadata: session name, playtime, game build, save timestamp, creative/modded flags, space elevator status, and gameMode (1.2 Game Mode economy multipliers, node randomization, AGS cheats; absent = vanilla) — fetch first to orient on which factory world this is. When gameMode multipliers are present, vanilla recipe ratios do NOT apply; production_planner accounts for them automatically",
			"data":        s.buildOverviewSection(),
		},
		"progression": map[string]any{
			"description": "Unlock progress: current tier, milestones purchased per tier, active milestone, MAM research, AWESOME shop purchases, unlocked alternate recipes, space elevator phase — use to ground what the player can and cannot build yet",
			"data":        s.buildProgressionSection(),
		},
		"player": map[string]any{
			"description": "Player state: inventory items with counts, equipped gear, position, unlocked inventory size — use to check what materials are on hand",
			"data":        s.buildPlayerSection(),
		},
		"production_lines": map[string]any{
			"description": "Belt/pipe-connected production lines — each a group of machines physically linked by conveyors/pipes, named by the nearest player map marker (or a compass sector when none is near). Per line: machines grouped by building+recipe with status counts, transport types (belt/pipe), boundary terminals it attaches to (storage, sinks, train docking stations — building type, not player station name yet), and individual problem machines (input_limited/output_limited/blocked_downstream/starved_upstream/idle) with position; an input_limited or starved machine carries limitingInput naming the constraining item (the decisive datum for 'which input is short'). inboundBeltCeiling is the slowest belt (items/min) feeding the line's machine inputs — the delivery throughput limit; deliveryLimited flags when the line's largest externally-supplied item demand (item + requiredPerMin) exceeds that ceiling, i.e. the feed belt physically cannot deliver enough — distinguishing a DELIVERY bottleneck (upgrade the belt) from a PRODUCTION shortfall (build more machines; see flow_balance). The delivery flag is conservative: it compares the heaviest required feed against the slowest inbound belt and cannot yet map a specific item to a specific belt, and a machine fed via a splitter has no direct belt edge so its line may report no ceiling. Two physically separate lines of the same recipe appear separately. unconnectedMachines counts machines with no belt/pipe link (see the machines section for those). Use to answer 'what are my production lines' and 'where is the problem'",
			"data":        s.buildProductionLinesSection(),
		},
		"logistics": map[string]any{
			"description": "Transport networks: trains with named stations and timetables, drone routes with station tags, trucks and truck stations — use to understand how materials move between factories",
			"data":        s.buildLogisticsSection(),
		},
		"resource_nodes": map[string]any{
			"description": "Resource extraction: count of occupied resource nodes and extractors by type. Node resource types and purities require static map reference data (not yet included)",
			"data":        s.buildResourceNodesSection(),
		},
		"power": map[string]any{
			"description": "Power grid: circuit count, generators by type and fuel with producing counts, battery storage charge — use to assess generation mix; MW capacity requires reference data, so counts are what the save provides",
			"data":        s.buildPowerSection(),
		},
	}
	// These high-cardinality sections are emitted whole for ordinary saves.
	// When one crosses RESULT_UNIT_BYTES, it is partitioned deterministically
	// along its natural top-level groups (machine/recipe groups, geography
	// bases, and storage/depot item groups). Each partial map retains its field
	// name, and the section suffix identifies that group and its ordinal.
	emitBoundedSection(
		sections,
		"geography",
		"Spatial layout: bases (clusters of machines grouped by physical proximity, NOT belt connectivity — see production_lines for connected groups), each named by the nearest player map marker (or a compass sector) with a machine count, per-kind breakdown, and world-coordinate bounds; the player's map markers (name + position); visited biome areas; and resource-node usage (total nodes, and the extractors occupying nodes with the resource each yields — node purity is not in the save). Use to answer 'where is my X' and 'what does my map look like'",
		s.buildGeographySection(),
	)
	emitBoundedSection(
		sections,
		"machines",
		"Built production machines aggregated by building + recipe + clock speed, with producing counts, somersloop-amplified counts, measured productivity (rolling in-game window), and a status breakdown per group; extractors by type — use to assess factory layout and find idle machines. Status is derived from measured productivity, not the instantaneous producing flag (which reads false in saves taken while stopped). status keys: balanced (producing at capacity), input_limited (below capacity, constrained by a thin input — see the per-machine limitingInput in production_lines), output_limited (below capacity, output backing up), blocked_downstream (output fully backed up), starved_upstream (an ingredient ran out), unconfigured (no recipe set), idle (not producing, cause undetermined — the save has no power-outage flag, so a power cause is NOT asserted). A group with no status key is fully balanced.",
		s.buildMachinesSection(),
	)
	emitBoundedSection(
		sections,
		"production_summary",
		"Machines aggregated per recipe with effective capacity (clock x somersloop boost, in 100%-clock machine equivalents), somersloop counts, measured productivity, and a status breakdown (see the machines section for status keys; idle means cause-undetermined, not a power claim). Do not invent per-minute item rates; effectiveCapacity x recipe base rate from the production_planner reference module gives max output. For a per-base supply/demand/buffer view with computed per-minute rates, use flow_balance instead",
		s.buildProductionSection(),
	)
	emitBoundedSection(
		sections,
		"flow_balance",
		"Per-base item flow model — for each base (the same proximity clusters as geography), every item's computed production/min (rated AND measured throughput), consumption/min, net balance, in-base storage buffer, and the producing/consuming recipes with their rates. This is the section for 'why is my factory short on X' and 'where does the deficit land': net < 0 means in-base demand exceeds supply; consumers surfaces hidden draws (e.g. an alt recipe quietly eating wire). rawSupplied means an in-base extractor mines the item, so a negative net is fed by mining, not a shortfall. Rates come from recipe durations: somersloop boost amplifies output only, consumption is clock-only. Cross-base belts are not modeled, so a surplus in another base is not netted here. Items are ordered most-imbalanced first",
		s.buildFlowBalanceSection(),
	)
	emitBoundedSection(
		sections,
		"storage",
		"Stored materials: per-item totals across all storage containers, container counts, and the dimensional depot's uploaded items — use to find available materials beyond the player's pockets",
		s.buildStorageSection(),
	)
	return map[string]any{
		"type": "result",
		"identity": map[string]any{
			"saveName": s.header.SessionName,
			"gameId":   "satisfactory",
		},
		"summary":  s.buildSummary(),
		"sections": sections,
	}
}

func emitBoundedSection(sections map[string]any, name, description string, data map[string]any) {
	if encoded, err := json.Marshal(data); err == nil && len(encoded) <= RESULT_UNIT_BYTES {
		sections[name] = map[string]any{"description": description, "data": data}
		return
	}

	fragments := splitSectionData(name, data)
	for i, fragment := range fragments {
		field := "part"
		for key := range fragment {
			field = strings.ReplaceAll(key, "_", "-")
		}
		sectionName := fmt.Sprintf("%s:%s:%04d", name, field, i+1)
		sections[sectionName] = map[string]any{"description": description, "data": fragment}
	}
}

func splitSectionData(section string, data map[string]any) []map[string]any {
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var fragments []map[string]any
	for _, key := range keys {
		parts := splitSectionField(section, key, data[key], maxSectionFragments-len(fragments))
		for _, part := range parts {
			if len(fragments) < maxSectionFragments {
				fragments = append(fragments, part)
				continue
			}
			mergeSectionFragment(fragments[len(fragments)-1], part)
		}
	}
	return fragments
}

func splitSectionField(section, key string, value any, remaining int) []map[string]any {
	whole := map[string]any{key: value}
	encoded, marshalErr := json.Marshal(whole)
	if marshalErr == nil && len(encoded) <= RESULT_UNIT_BYTES {
		return []map[string]any{whole}
	}

	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Slice:
		return splitSectionSlice(section, key, rv, remaining)
	case reflect.Map:
		if key == "dimensionalDepot" {
			if pages := splitItemGroup(section, key, value, remaining); pages != nil {
				return pages
			}
		}
		return splitSectionMap(section, key, rv)
	default:
		if marshalErr == nil {
			logOversizedAtomic(section, len(encoded))
		}
		return []map[string]any{whole}
	}
}

// Find the largest fitting prefix, starting with a single element. The caller
// handles an indivisible element that is too large.
func sectionEnd(start, length int, fits func(int) bool) int {
	if !fits(start + 1) {
		return start
	}
	low, high := start+1, start+2
	for high <= length && fits(high) {
		low = high
		high = start + 2*(high-start)
	}
	if high > length {
		high = length + 1
	}
	for low+1 < high {
		mid := low + (high-low)/2
		if fits(mid) {
			low = mid
		} else {
			high = mid
		}
	}
	// low is the last encoded boundary that fit.
	return low
}

// A single base or depot can itself exceed a section. Keep its identity and
// omission count on every page. Offsets refer to the emitted list, so two
// consecutive bases with the same display name remain distinguishable.
func splitItemGroup(section, key string, raw any, remaining int) []map[string]any {
	group, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	items, ok := group["items"].([]map[string]any)
	if !ok || len(items) < 2 || remaining < 2 {
		return nil
	}
	var parts []map[string]any
	for start := 0; start < len(items); {
		if len(parts) >= remaining {
			return nil // Preserve the whole group under the fragment cap.
		}
		page := maps.Clone(group)
		page["itemOffset"], page["itemListLength"] = start, len(items)
		part := map[string]any{key: page}
		if key != "dimensionalDepot" {
			part[key] = []map[string]any{page}
		}
		end := sectionEnd(start, len(items), func(end int) bool {
			page["items"] = items[start:end]
			encoded, err := json.Marshal(part)
			return err == nil && len(encoded) <= RESULT_UNIT_BYTES
		})
		if end == start {
			end++
			page["items"] = items[start:end]
			if encoded, err := json.Marshal(part); err == nil {
				logOversizedAtomic(section, len(encoded))
			}
		}
		page["items"] = items[start:end:end]
		parts = append(parts, part)
		start = end
	}
	return parts
}

func splitSectionSlice(section, key string, value reflect.Value, remaining int) []map[string]any {
	var fragments []map[string]any
	for start := 0; start < value.Len(); {
		if len(fragments) >= remaining-1 {
			fragments = append(fragments, map[string]any{key: value.Slice(start, value.Len()).Interface()})
			break
		}
		end := sectionEnd(start, value.Len(), func(end int) bool {
			encoded, err := json.Marshal(map[string]any{key: value.Slice(start, end).Interface()})
			return err == nil && len(encoded) <= RESULT_UNIT_BYTES
		})
		if end == start {
			if key == "bases" || key == "byBase" {
				if pages := splitItemGroup(
					section,
					key,
					value.Index(start).Interface(),
					remaining-len(fragments),
				); pages != nil {
					fragments = append(fragments, pages...)
					start++
					continue
				}
			}
			end++
			if encoded, err := json.Marshal(map[string]any{key: value.Slice(start, end).Interface()}); err == nil {
				logOversizedAtomic(section, len(encoded))
			}
		}
		fragments = append(fragments, map[string]any{key: value.Slice(start, end).Interface()})
		start = end
	}
	return fragments
}

func splitSectionMap(section, key string, value reflect.Value) []map[string]any {
	mapKeys := value.MapKeys()
	sort.Slice(mapKeys, func(i, j int) bool {
		return fmt.Sprint(mapKeys[i].Interface()) < fmt.Sprint(mapKeys[j].Interface())
	})
	fragments := make([]map[string]any, 0)
	part := reflect.MakeMap(value.Type())
	for _, mapKey := range mapKeys {
		if len(fragments) == maxSectionFragments-1 {
			part.SetMapIndex(mapKey, value.MapIndex(mapKey))
			continue
		}
		candidate := reflect.MakeMap(value.Type())
		iter := part.MapRange()
		for iter.Next() {
			candidate.SetMapIndex(iter.Key(), iter.Value())
		}
		candidate.SetMapIndex(mapKey, value.MapIndex(mapKey))
		encoded, err := json.Marshal(map[string]any{key: candidate.Interface()})
		if err == nil && len(encoded) <= RESULT_UNIT_BYTES {
			part = candidate
			continue
		}
		if part.Len() == 0 {
			logOversizedAtomic(section, len(encoded))
			part = candidate
			continue
		}
		fragments = append(fragments, map[string]any{key: part.Interface()})
		part = reflect.MakeMap(value.Type())
		part.SetMapIndex(mapKey, value.MapIndex(mapKey))
	}
	if part.Len() > 0 {
		fragments = append(fragments, map[string]any{key: part.Interface()})
	}
	return fragments
}

func mergeSectionFragment(dst, src map[string]any) {
	for key, value := range src {
		existing, ok := dst[key]
		if !ok {
			dst[key] = value
			continue
		}
		a, b := reflect.ValueOf(existing), reflect.ValueOf(value)
		switch {
		case a.Kind() == reflect.Slice && b.Kind() == reflect.Slice:
			dst[key] = reflect.AppendSlice(a, b).Interface()
		case a.Kind() == reflect.Map && b.Kind() == reflect.Map:
			iter := b.MapRange()
			for iter.Next() {
				a.SetMapIndex(iter.Key(), iter.Value())
			}
		}
	}
}

func logOversizedAtomic(section string, bytes int) {
	fmt.Fprintf(
		stderr(),
		"satisfactory: section %s atomic element is %d bytes (limit %d)\n",
		section,
		bytes,
		RESULT_UNIT_BYTES,
	)
}
