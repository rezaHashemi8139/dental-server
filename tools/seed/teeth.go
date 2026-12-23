package main

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
)

// Teeth as FDI codes of permanent teeth (quadrants 1-4, positions 1-8), the only
// ones the desktop app's tooth chart reads (src/lib/teeth.ts in dental-desktop).

// Tooth patterns named by toothRule.Pattern in dataset.json.
const (
	teethNone      = "none"
	teethSingle    = "single"
	teethPosterior = "posterior"
	teethOneOrTwo  = "oneOrTwo"
	teethBridge    = "bridge"
	teethAnterior  = "anterior"
	teethMolars    = "molars"
	teethQuadrant  = "quadrant"
	teethUpperArch = "upperArch"
	teethFullMouth = "fullMouth"
)

const (
	quadrants            = 4
	positionsPerQuadrant = 8
	firstPremolar        = 4
	secondMolar          = 7
)

type tooth struct {
	quadrant, position int
}

func (t tooth) code() string {
	return strconv.Itoa(t.quadrant*10 + t.position)
}

// formatTeeth writes teeth as the desktop app does: codes sorted, comma-separated.
func formatTeeth(teeth []tooth) string {
	codes := make([]string, 0, len(teeth))
	for _, t := range teeth {
		codes = append(codes, t.code())
	}
	slices.Sort(codes)
	return strings.Join(slices.Compact(codes), ",")
}

func allTeeth() []tooth {
	var teeth []tooth
	for q := 1; q <= quadrants; q++ {
		for pos := 1; pos <= positionsPerQuadrant; pos++ {
			teeth = append(teeth, tooth{q, pos})
		}
	}
	return teeth
}

// teeth picks plausible teeth for a treatment type, by the first tooth rule whose
// keyword is in its name; a type no rule knows gets one tooth, two or none.
func (p *planner) teeth(typeName string, rng *rand.Rand) string {
	pattern := ""
	name := strings.ToLower(typeName)
	for _, rule := range p.ds.ToothRules {
		if slices.ContainsFunc(rule.Keywords, func(k string) bool { return strings.Contains(name, strings.ToLower(k)) }) {
			pattern = rule.Pattern
			break
		}
	}
	if pattern == "" {
		pattern = []string{teethSingle, teethOneOrTwo, teethNone}[rng.IntN(3)]
	}
	return formatTeeth(teethFor(pattern, rng))
}

func teethFor(pattern string, rng *rand.Rand) []tooth {
	quadrant := 1 + rng.IntN(quadrants)
	switch pattern {
	case teethNone:
		return nil
	case teethPosterior:
		return []tooth{{quadrant, firstPremolar + rng.IntN(secondMolar-firstPremolar+1)}}
	case teethOneOrTwo:
		position := 1 + rng.IntN(positionsPerQuadrant-1)
		if rng.IntN(2) == 0 {
			return []tooth{{quadrant, position}}
		}
		return []tooth{{quadrant, position}, {quadrant, position + 1}}
	case teethBridge:
		position := 3 + rng.IntN(3)
		return []tooth{{quadrant, position}, {quadrant, position + 1}, {quadrant, position + 2}}
	case teethAnterior:
		upper := 1
		if rng.IntN(3) == 0 {
			upper = 3
		}
		return []tooth{{upper, 1}, {upper, 2}, {upper, 3}, {upper + 1, 1}, {upper + 1, 2}, {upper + 1, 3}}
	case teethMolars:
		return []tooth{{1, 6}, {2, 6}, {3, 6}, {4, 6}}
	case teethQuadrant:
		var teeth []tooth
		for pos := 1; pos <= positionsPerQuadrant; pos++ {
			teeth = append(teeth, tooth{quadrant, pos})
		}
		return teeth
	case teethUpperArch:
		var teeth []tooth
		for pos := 1; pos <= positionsPerQuadrant; pos++ {
			teeth = append(teeth, tooth{1, pos}, tooth{2, pos})
		}
		return teeth
	case teethFullMouth:
		return allTeeth()
	default: // teethSingle and unknown patterns
		return []tooth{{quadrant, 1 + rng.IntN(positionsPerQuadrant)}}
	}
}
