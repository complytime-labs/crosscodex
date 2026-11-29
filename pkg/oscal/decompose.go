package oscal

import (
	"slices"
	"strconv"
	"strings"
	"unicode"

	oscalTypes "github.com/defenseunicorns/go-oscal/src/types/oscal-1-1-3"
)

// DefaultRequirementPartNames is the requirement part name list used when the
// parser is given none: the OSCAL "statement" part. Callers must not mutate
// it; copy it to derive another list.
var DefaultRequirementPartNames = []string{"statement"}

// DecomposeStatements turns an OSCAL control into its control row and one row
// per part of its requirement part.
//
// The requirement part is found by findRequirementPart: for each name in
// requirementParts, in order, the first direct child part of the control with
// that name whose subtree holds non-blank prose. No other part (guidance,
// overview, ...) contributes text, so a control without a requirement part
// gets a single ClassRequirement row with blank text.
//
// When the requirement part has no child parts, the control is a single
// ClassRequirement row carrying the part's prose. Otherwise every child part,
// whatever its name, is walked to any depth. The control row and each part row
// with children is a ClassSection, its prose a lead-in, unless that prose is
// not blank while every part below it is blank: then it is a ClassRequirement
// carrying the prose (isSection). A leaf is a ClassRequirement row. Each row's
// ID is derived from its part ID against its parent row's ID
// (deriveChildID); it records Props "parent-id" and "source-part" and the
// part's published label and sort-id. Parts decoded from JSON are a finite
// tree, so the walk terminates without a depth bound.
func DecomposeStatements(ctrl oscalTypes.Control, groupID string, params map[string]string, requirementParts []string) []ControlItem {
	control := ControlItem{
		ID:      ctrl.ID,
		Title:   ctrl.Title,
		Class:   ClassRequirement,
		GroupID: groupID,
		Props:   make(map[string]string),
	}
	setPublishedProps(control.Props, ctrl.Props)

	req := findRequirementPart(ctrl, requirementParts)
	if req == nil {
		return []ControlItem{control}
	}
	control.Text = CleanProse(req.Prose, params)
	if req.Parts == nil || len(*req.Parts) == 0 {
		return []ControlItem{control}
	}
	if isSection(control.Text, *req.Parts) {
		control.Class = ClassSection
	}
	return appendPartRows([]ControlItem{control}, ctrl.ID, *req.Parts, groupID, params)
}

// appendPartRows appends a row for each part, in document order, each followed
// by the rows of its own child parts.
func appendPartRows(rows []ControlItem, parentID string, parts []oscalTypes.Part, groupID string, params map[string]string) []ControlItem {
	for idx, part := range parts {
		hasChildren := part.Parts != nil && len(*part.Parts) > 0
		text := CleanProse(part.Prose, params)
		row := ControlItem{
			ID:       deriveChildID(parentID, part, idx),
			Text:     text,
			Class:    ClassRequirement,
			ParentID: parentID,
			GroupID:  groupID,
			Props: map[string]string{
				"parent-id":   parentID,
				"source-part": part.ID,
			},
		}
		if hasChildren && isSection(text, *part.Parts) {
			row.Class = ClassSection
		}
		setPublishedProps(row.Props, part.Props)
		rows = append(rows, row)
		if hasChildren {
			rows = appendPartRows(rows, row.ID, *part.Parts, groupID, params)
		}
	}
	return rows
}

// isSection reports whether a row with the given prose and child parts is a
// section: its prose only leads in to requirement text below it. A row whose
// prose is not blank but whose children hold none is itself the requirement;
// were it a section, analysis would skip its prose and nothing would report
// it.
func isSection(text string, children []oscalTypes.Part) bool {
	return strings.TrimSpace(text) == "" || slices.ContainsFunc(children, hasProse)
}

// findRequirementPart returns the control's requirement part: for each name in
// order, the first direct child part with that name whose subtree has prose.
// It returns nil when no name yields one.
func findRequirementPart(ctrl oscalTypes.Control, names []string) *oscalTypes.Part {
	if ctrl.Parts == nil {
		return nil
	}
	for _, name := range names {
		for i := range *ctrl.Parts {
			part := &(*ctrl.Parts)[i]
			if part.Name == name && hasProse(*part) {
				return part
			}
		}
	}
	return nil
}

// hasProse reports whether the part or any part below it has non-blank prose.
func hasProse(part oscalTypes.Part) bool {
	if strings.TrimSpace(part.Prose) != "" {
		return true
	}
	if part.Parts == nil {
		return false
	}
	for _, child := range *part.Parts {
		if hasProse(child) {
			return true
		}
	}
	return false
}

// prosePartNames returns the sorted, deduplicated names of the control's
// direct child parts whose subtree has prose. Unnamed parts are skipped: a
// blank name cannot be configured as a requirement part name.
func prosePartNames(ctrl oscalTypes.Control) []string {
	if ctrl.Parts == nil {
		return nil
	}
	var names []string
	for _, part := range *ctrl.Parts {
		if part.Name != "" && hasProse(part) {
			names = append(names, part.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// deriveChildID returns the ID of a part's row. A part with an id keeps it
// verbatim: the source chose it, and any rewrite could collide with another
// item or hide where the row came from. A part without an id is named from its
// published label, {parentID}.{label} with the label reduced by labelToken, or
// failing that by position, {parentID}.{index+1}.
func deriveChildID(parentID string, part oscalTypes.Part, index int) string {
	if part.ID != "" {
		return part.ID
	}
	if label, ok := selectProp(part.Props, PropLabel); ok {
		if token := labelToken(label); token != "" {
			return parentID + "." + token
		}
	}
	return parentID + "." + strconv.Itoa(index+1)
}

// labelToken reduces a label such as "a." or "(1)" to the characters an item
// ID may carry (letters, digits, ".", "-", "_") and trims leading and trailing
// dots, so "a." becomes "a" and "(1)" becomes "1".
func labelToken(label string) string {
	token := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			return r
		}
		return -1
	}, label)
	return strings.Trim(token, ".")
}
