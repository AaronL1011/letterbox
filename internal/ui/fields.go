package ui

import "slices"

type fieldMsg struct{ Name, Msg string }

func sortedFields(m map[string]string) []fieldMsg {
	out := make([]fieldMsg, 0, len(m))
	for k, v := range m {
		out = append(out, fieldMsg{k, v})
	}
	slices.SortFunc(out, func(a, b fieldMsg) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	return out
}
