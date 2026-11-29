package gh

import "encoding/json"

const stacksFields = "stack{number size baseRefName} stackEntry{position}"

// stacksSpec is strict: a stack the lookup couldn't read must not be mistaken
// for "not stacked".
var stacksSpec = batchSpec{
	label: "stacks", aliasPrefix: "pr", field: "pullRequest",
	selection: stacksFields, maxPRs: 100, strict: true,
}

// stackFacts is a PR's stack membership; Stack is nil and Position 0 when the
// PR is not stacked.
type stackFacts struct {
	Stack    *PRStack
	Position int
}

// fetchStacks looks up stack membership for every ref, batching every repo into
// one aliased request per chunk. A failing repo leaves the others' results in
// the map and joins its error into err.
func (s GraphSource) fetchStacks(refs []PRRef) (map[PRRef]stackFacts, error) {
	out := make(map[PRRef]stackFacts, len(refs))
	err := s.fetchAliased(stacksSpec, refs, func(ref PRRef, raw json.RawMessage) error {
		var ql struct {
			Stack      *PRStack `json:"stack"`
			StackEntry *struct {
				Position int `json:"position"`
			} `json:"stackEntry"`
		}
		if err := json.Unmarshal(raw, &ql); err != nil {
			return err
		}
		f := stackFacts{Stack: ql.Stack}
		if ql.StackEntry != nil {
			f.Position = ql.StackEntry.Position
		}
		sanitize(&f)
		out[ref] = f
		return nil
	})
	return out, err
}
