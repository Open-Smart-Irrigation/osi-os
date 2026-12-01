package main

import (
	"context"
	"math"
	"regexp"
	"slices"

	"osi-edge/internal/jsvalue"
)

type journalResearchVersion struct {
	code    string
	version float64
}

type journalResearchUnit struct {
	code  string
	roles []string
}

type journalResearchGenerator struct {
	name, contract string
	version        float64
	count          int
}

type journalResearchSummary struct {
	entries, values, noContext, unpinned int
	rangeStart, rangeEnd, recorded       [2]jsvalue.Value
	plots, zones                         []string
	templates, layouts                   []journalResearchVersion
	units                                []journalResearchUnit
	generators                           []journalResearchGenerator
}

var journalResearchContextHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func scanJournalResearch(ctx context.Context, r *journalResearch) (journalResearchSummary, error) {
	var summary journalResearchSummary
	plots, zones := map[string]struct{}{}, map[string]struct{}{}
	templates, layouts := map[string]bool{}, map[string]bool{}
	units := map[string][]string{}
	generators := map[journalResearchGenerator]int{}
	rememberVersion := func(seen map[string]bool, dst *[]journalResearchVersion, code, version jsvalue.Value) {
		key := code.MustString() + "\x00" + version.MustString()
		if !seen[key] {
			seen[key] = true
			*dst = append(*dst, journalResearchVersion{code: code.MustString(), version: version.MustNumber()})
		}
	}
	err := r.eachPage(ctx, func(entries []jsvalue.Value) error {
		for _, entry := range entries {
			data := entry.Get("values").List
			summary.entries++
			summary.values += len(data)
			if plot := entry.Get("plot_uuid"); plot.Truthy() {
				plots[plot.MustString()] = struct{}{}
			}
			if zone := entry.Get("zone_uuid"); zone.Truthy() {
				zones[zone.MustString()] = struct{}{}
			}
			rememberVersion(templates, &summary.templates, entry.Get("template_code"), entry.Get("template_version"))
			rememberVersion(layouts, &summary.layouts, entry.Get("layout_code"), entry.Get("layout_version"))
			for _, value := range data {
				for _, field := range []struct{ column, role string }{
					{"entered_unit_code", "entered"}, {"unit_code", "canonical"},
				} {
					if unit := value.Get(field.column); unit.Truthy() {
						code := unit.MustString()
						if !slices.Contains(units[code], field.role) {
							units[code] = append(units[code], field.role)
						}
					}
				}
			}
			start := entry.Get("occurred_start")
			end := entry.Get("occurred_end")
			if !end.Truthy() {
				end = start
			}
			widenResearchRange(&summary.rangeStart, start)
			widenResearchRange(&summary.rangeEnd, end)
			widenResearchRange(&summary.recorded, entry.Get("recorded_at"))
			frozen := entry.Get("context_json")
			if frozen.Kind == jsvalue.Null || frozen.Kind == jsvalue.Undefined {
				summary.noContext++
				continue
			}
			if frozen.Kind == jsvalue.String {
				frozen, _ = jsvalue.Parse([]byte(frozen.MustString()))
			}
			name := frozen.Get("generator_name")
			version, err := frozen.Get("generator_version").CoerceNumber()
			if err != nil {
				return err
			}
			contract := frozen.Get("generator_contract_sha256")
			if name.Kind == jsvalue.String && name.Truthy() &&
				version > 0 && version == math.Trunc(version) && !math.IsInf(version, 0) &&
				contract.Kind == jsvalue.String && journalResearchContextHash.MatchString(contract.MustString()) {
				key := journalResearchGenerator{name: name.MustString(), version: version, contract: contract.MustString()}
				generators[key]++
			} else {
				summary.unpinned++
			}
		}
		return nil
	})
	if err != nil {
		return summary, err
	}
	summary.plots, summary.zones = researchSortedKeys(plots), researchSortedKeys(zones)
	sortResearchVersions(summary.templates)
	sortResearchVersions(summary.layouts)
	for _, code := range researchSortedKeys(units) {
		roles := units[code]
		slices.Sort(roles)
		summary.units = append(summary.units, journalResearchUnit{code: code, roles: roles})
	}
	for generator, count := range generators {
		generator.count = count
		summary.generators = append(summary.generators, generator)
	}
	slices.SortFunc(summary.generators, func(a, b journalResearchGenerator) int {
		if order := researchStringCompare(a.name, b.name); order != 0 {
			return order
		}
		if order := compareResearchNumber(a.version, b.version); order != 0 {
			return order
		}
		return researchStringCompare(a.contract, b.contract)
	})
	return summary, nil
}

func widenResearchRange(bounds *[2]jsvalue.Value, value jsvalue.Value) {
	if !bounds[0].Truthy() || researchStringCompare(value.MustString(), bounds[0].MustString()) < 0 {
		bounds[0] = value
	}
	if !bounds[1].Truthy() || researchStringCompare(value.MustString(), bounds[1].MustString()) > 0 {
		bounds[1] = value
	}
}

func researchSortedKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, researchStringCompare)
	return keys
}

func compareResearchNumber(a, b float64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func sortResearchVersions(versions []journalResearchVersion) {
	slices.SortStableFunc(versions, func(a, b journalResearchVersion) int {
		if order := researchStringCompare(a.code, b.code); order != 0 {
			return order
		}
		return compareResearchNumber(a.version, b.version)
	})
}
