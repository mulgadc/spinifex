package run

import "slices"

// duplicateCreates lists the addresses that the plan creates and the record already lists as applied.
func duplicateCreates(actions map[string]string, applied []AppliedResource) []string {
	var out []string
	for _, a := range applied {
		if actions[a.Address] == "create" && !slices.Contains(out, a.Address) {
			out = append(out, a.Address)
		}
	}
	slices.Sort(out)
	return out
}
