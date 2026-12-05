package lifecycle

import (
	"fmt"
	"sort"
)

func ValidateState(s State) error {
	if s.SchemaVersion != 2 {
		return fmt.Errorf("unsupported lifecycle schema %d", s.SchemaVersion)
	}
	for key, r := range s.Resources {
		if r == nil || key != r.Key || key.ID == "" {
			return fmt.Errorf("invalid resource %q", key.String())
		}
		if r.Owner != nil {
			if _, ok := s.Resources[*r.Owner]; !ok {
				return fmt.Errorf("dangling owner for %s", key.String())
			}
		}
		seenRequirements := map[ResourceKey]bool{}
		for _, dep := range r.Requires {
			if seenRequirements[dep] {
				return fmt.Errorf("duplicate requirement %s for %s", dep.String(), key.String())
			}
			seenRequirements[dep] = true
			if _, ok := s.Resources[dep]; !ok {
				return fmt.Errorf("dangling requirement for %s", key.String())
			}
		}
	}
	_, err := s.OwnedDeleteOrder(ResourceKey{})
	return err
}

func (s State) OwnedDeleteOrder(root ResourceKey) ([]ResourceKey, error) {
	owned := map[ResourceKey]bool{}
	for key := range s.Resources {
		if root.ID == "" {
			owned[key] = true
			continue
		}
		visited := map[ResourceKey]bool{}
		for current, ok := key, true; ok; {
			if current == root {
				owned[key] = true
				break
			}
			if visited[current] {
				return nil, fmt.Errorf("resource owner cycle at %s", current.String())
			}
			visited[current] = true
			r := s.Resources[current]
			if r == nil || r.Owner == nil {
				break
			}
			current, ok = *r.Owner, s.Resources[*r.Owner] != nil
		}
	}
	dependents := map[ResourceKey][]ResourceKey{}
	for key := range owned {
		r := s.Resources[key]
		if r.Owner != nil && owned[*r.Owner] {
			dependents[*r.Owner] = append(dependents[*r.Owner], key)
		}
		for _, dep := range r.Requires {
			if owned[dep] {
				dependents[dep] = append(dependents[dep], key)
			}
		}
	}
	for key := range dependents {
		sort.Slice(dependents[key], func(i, j int) bool {
			return dependents[key][i].String() < dependents[key][j].String()
		})
	}
	marks := map[ResourceKey]uint8{}
	order := []ResourceKey{}
	var visit func(ResourceKey) error
	visit = func(key ResourceKey) error {
		if marks[key] == 2 {
			return nil
		}
		if marks[key] == 1 {
			return fmt.Errorf("resource dependency cycle at %s", key.String())
		}
		marks[key] = 1
		for _, child := range dependents[key] {
			if err := visit(child); err != nil {
				return err
			}
		}
		marks[key] = 2
		order = append(order, key)
		return nil
	}
	for _, key := range s.SortedKeys() {
		if owned[key] {
			if err := visit(key); err != nil {
				return nil, err
			}
		}
	}
	return order, nil
}
