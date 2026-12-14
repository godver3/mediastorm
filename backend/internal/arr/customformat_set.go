package arr

import (
	"fmt"
	"sort"
)

func (c *CompiledFormat) evaluate(r *Release, explain bool) (bool, []ConditionResult) {
	var details []ConditionResult
	if len(c.groups) == 0 {
		// An empty custom format matches everything in *arr.
		return true, nil
	}
	all := true
	for _, g := range c.groups {
		anyMatch := false
		requiredFailed := false
		for _, cs := range g.specs {
			raw, err := cs.eval(r)
			if err != nil {
				reportMatchFailure(c.Format.Name, err)
			}
			match := raw
			if cs.spec.Negate {
				match = !raw
			}
			if err != nil {
				// Never let a timeout award a format, but never let it
				// silently lift a penalty either.
				match = c.timeoutMatches
			}
			if match {
				anyMatch = true
			} else if cs.spec.Required {
				requiredFailed = true
			}
			if explain {
				cr := ConditionResult{Name: cs.spec.Name, Implementation: cs.spec.Implementation, Description: cs.describe,
					Negate: cs.spec.Negate, Required: cs.spec.Required, Matched: match}
				if err != nil {
					cr.Error = err.Error()
				}
				details = append(details, cr)
			} else if !all {
				break
			}
		}
		if requiredFailed || !anyMatch {
			all = false
			if !explain {
				return false, nil
			}
		}
	}
	return all, details
}

// FormatSet is a set of compiled custom formats evaluated together.
type FormatSet struct {
	formats []*CompiledFormat
	byKey   map[string]*CompiledFormat
}

// NewFormatSet compiles formats for an app. Formats that fail to compile are
// returned as errors and left out of the set.
func NewFormatSet(app App, formats []CustomFormat) (*FormatSet, []error) {
	set := &FormatSet{byKey: map[string]*CompiledFormat{}}
	var errs []error
	for _, cf := range formats {
		compiled, err := Compile(app, cf)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		key := cf.Key()
		if _, dup := set.byKey[key]; dup {
			errs = append(errs, &CompileError{Format: cf.Name, Err: fmt.Errorf("duplicate custom format %q", key)})
			continue
		}
		set.byKey[key] = compiled
		set.formats = append(set.formats, compiled)
	}
	sort.SliceStable(set.formats, func(i, j int) bool { return set.formats[i].Format.Name < set.formats[j].Format.Name })
	return set, errs
}

// Len returns the number of formats.
func (s *FormatSet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.formats)
}

// Get returns the compiled format with a key.
func (s *FormatSet) Get(key string) (*CompiledFormat, bool) {
	if s == nil {
		return nil, false
	}
	c, ok := s.byKey[key]
	return c, ok
}

// Formats returns the compiled formats ordered by name.
func (s *FormatSet) Formats() []*CompiledFormat {
	if s == nil {
		return nil
	}
	return s.formats
}

// MatchKeys returns the keys of the formats matching a release, ordered by
// name like *arr does. Only formats whose key is in limit are evaluated when
// limit is non-nil.
func (s *FormatSet) MatchKeys(r *Release, limit map[string]int) []string {
	if s == nil {
		return nil
	}
	var out []string
	for _, c := range s.formats {
		key := c.Format.Key()
		if limit != nil {
			if _, ok := limit[key]; !ok {
				continue
			}
		}
		if c.Matches(r) {
			out = append(out, key)
		}
	}
	return out
}
