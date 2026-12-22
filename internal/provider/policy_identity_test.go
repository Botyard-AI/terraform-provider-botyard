package provider

import "fmt"

// liveRuleIDs applies the deployed API's rule identity contract to a test
// double: assign_rule_ids in core/src/botyard_core/tool_policies/engine/identity.py.
type liveRuleIDs struct {
	doc  *policyDocument
	next int
}

func (s *liveRuleIDs) fresh() string {
	s.next++
	return fmt.Sprintf("r_%026d", s.next)
}

// put stores a write. Known IDs survive in any list and unknown IDs are always
// replaced. False means 422: the write both adds and removes IDs.
func (s *liveRuleIDs) put(doc policyDocument, creating bool) bool {
	known := map[string]bool{}
	if s.doc != nil && !creating {
		for _, rules := range s.doc.groups() {
			for _, r := range rules {
				known[r.ID] = true
			}
		}
	}
	kept, added := 0, []*policyRule{}
	for _, rules := range doc.groups() {
		for i := range rules {
			if known[rules[i].ID] {
				kept++
			} else {
				added = append(added, &rules[i])
			}
		}
	}
	if len(added) > 0 && kept < len(known) {
		return false
	}
	for _, r := range added {
		r.ID = s.fresh()
	}
	s.doc = &doc
	return true
}

// serve puts the stored IDs on a document rebuilt from the double's own
// representation. A rule changed outside Terraform gets a new ID.
func (s *liveRuleIDs) serve(doc policyDocument) {
	for group, rules := range doc.groups() {
		var stored []policyRule
		if s.doc != nil {
			stored = append(stored, s.doc.groups()[group]...)
		}
		for i := range rules {
			rules[i].ID = ""
			for j, old := range stored {
				if old.ID != "" && old.signature(group) == rules[i].signature(group) {
					rules[i].ID, stored[j].ID = old.ID, ""
					break
				}
			}
			if rules[i].ID == "" {
				rules[i].ID = s.fresh()
			}
		}
	}
	s.doc = &doc
}
