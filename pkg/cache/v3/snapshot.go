// Copyright 2018 Envoyproxy Authors
//
//   Licensed under the Apache License, Version 2.0 (the "License");
//   you may not use this file except in compliance with the License.
//   You may obtain a copy of the License at
//
//       http://www.apache.org/licenses/LICENSE-2.0
//
//   Unless required by applicable law or agreed to in writing, software
//   distributed under the License is distributed on an "AS IS" BASIS,
//   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//   See the License for the specific language governing permissions and
//   limitations under the License.

package cache

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"weak"

	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
)

// Snapshot is an internally consistent snapshot of xDS resources.
// Consistency is important for the convergence as different resource types
// from the snapshot may be delivered to the proxy in arbitrary order.
//
// A Snapshot builds its VersionMap lazily. Only the lock of the cache that holds the
// snapshot protects this work. Thus, do not set a Snapshot on more than one cache
// instance. You can set it on many nodes of the same cache.
//
// Do not change a Snapshot after you pass it to SetSnapshot, or after its VersionMap
// is built. This includes the Resources, the Items maps and the VersionMap. The cache
// keeps state for a set snapshot, and a change makes that state wrong.
type Snapshot struct {
	Resources [types.UnknownType]Resources

	// VersionMap holds the current hash map of all resources in the snapshot.
	// This field should remain nil until it is used, at which point should be
	// instantiated by calling ConstructVersionMap().
	// VersionMap is only to be used with delta xDS.
	VersionMap map[string]map[string]string

	// inheritedVersions holds versions taken from a previous snapshot for resources
	// that are the very same object under the same name. ConstructVersionMap uses
	// them instead of re-hashing and then drops them.
	inheritedVersions map[string]map[string]string

	// marshaled holds the bytes encoded while hashing in ConstructVersionMap when
	// keepMarshaled is set, so a delta response doesn't encode the same resource again.
	marshaled     map[string]map[string][]byte
	keepMarshaled bool

	// changes is set on a snapshot that WithChanges returns. It describes how the
	// snapshot differs from its parent.
	changes *snapshotChanges

	// origin records how the cache built VersionMap. Every write of VersionMap in this
	// package also writes origin, next to it. A struct copy holds the origin of
	// the original, so the copy does not own the VersionMap.
	origin versionMapOrigin

	// delta holds the delta state of this snapshot. Only the snapshot that owns the state
	// changes it. When the cache finds a struct copy, deltaRef gives the copy new state
	// first.
	delta *snapshotDeltaState
}

// snapshotRef is the returned snapshot value of a snapshot. It is comparable. It is the
// only type that the cache accepts from DeltaSubscription.ReturnedSnapshot. The weak
// pointer does not keep the snapshot in memory.
type snapshotRef struct{ p weak.Pointer[Snapshot] }

// versionMapOrigin records the snapshots that a VersionMap was built for and from.
type versionMapOrigin struct {
	// builtFor is the snapshot that the VersionMap was built for.
	builtFor weak.Pointer[Snapshot]
	// builtFrom is the parent that the VersionMap was built from. It is zero if the
	// cache built the VersionMap from all resources.
	builtFrom weak.Pointer[Snapshot]
}

// snapshotDeltaState is the delta watch state of one snapshot.
type snapshotDeltaState struct {
	// owner is the snapshot that this state belongs to.
	owner weak.Pointer[Snapshot]
	// ref is a snapshotRef for owner, boxed one time so responses do not allocate.
	ref any
	// diffs holds one entry for each earlier snapshot that a node moved from to owner.
	// It has at most maxSnapshotDiffs entries, the newest last.
	diffs []snapshotDiff
}

// maxSnapshotDiffs is the number of earlier snapshots that a snapshot keeps diffs for.
// The bound keeps the memory of a snapshot small when many nodes move to it from
// different snapshots.
const maxSnapshotDiffs = 16

// snapshotDiff holds the diffs from one earlier snapshot to the snapshot that holds it.
type snapshotDiff struct {
	// prev is the deltaRef value of the earlier snapshot.
	prev any
	// names maps a type URL to the names of that type that were updated, added or removed,
	// each name one time. The slice is never nil if the cache proved the diff. A nil slice
	// means that the cache could not prove the diff.
	names map[string][]string
}

// deltaRef returns the returned snapshot value of s. If s has no state, or the state
// belongs to another snapshot because s is a struct copy, deltaRef assigns a new state
// to s. It does not change a state that another snapshot can share.
//
// Call deltaRef only while the cache holds its lock exclusively, as SetSnapshot and
// CreateDeltaWatch do.
func (s *Snapshot) deltaRef() any {
	if r := s.existingRef(); r != nil {
		return r
	}
	self := weak.Make(s)
	s.delta = &snapshotDeltaState{owner: self, ref: any(snapshotRef{p: self})}
	return s.delta.ref
}

// existingRef returns the deltaRef value that s owns, or nil if s has none. Unlike
// deltaRef, it does not write to s.
func (s *Snapshot) existingRef() any {
	if s.delta == nil || s.delta.owner != weak.Make(s) {
		return nil
	}
	return s.delta.ref
}

// ownsVersionMap reports whether the cache built the VersionMap of s for s. A struct
// copy of a snapshot does not own the VersionMap that it shares with the original.
func (s *Snapshot) ownsVersionMap() bool {
	return s.VersionMap != nil && s.origin.builtFor == weak.Make(s)
}

// storedDiff returns the diffs from the snapshot that prevRef identifies, or nil.
func (st *snapshotDeltaState) storedDiff(prevRef any) *snapshotDiff {
	for i := range st.diffs {
		if st.diffs[i].prev == prevRef {
			return &st.diffs[i]
		}
	}
	return nil
}

// storeDiff records the names of typeURL for the move from the snapshot that prevRef
// identifies. If names is nil, the entry records that the cache cannot prove the diff.
// When the state has maxSnapshotDiffs earlier snapshots, it removes the oldest one first.
func (st *snapshotDeltaState) storeDiff(prevRef any, typeURL string, names []string) {
	d := st.storedDiff(prevRef)
	if d == nil {
		if len(st.diffs) >= maxSnapshotDiffs {
			st.diffs = slices.Delete(st.diffs, 0, 1)
		}
		st.diffs = append(st.diffs, snapshotDiff{prev: prevRef, names: make(map[string][]string, 1)})
		d = &st.diffs[len(st.diffs)-1]
	}
	d.names[typeURL] = names
}

// namesOf returns the names of typeURL that the changes update or delete. It returns an
// empty slice that is not nil for a type that the changes do not touch. It returns the same
// for a type URL that is not a known resource type.
func (c *snapshotChanges) namesOf(typeURL string) []string {
	index := GetResponseType(typeURL)
	if index == types.UnknownType || c.byIndex[index] == nil {
		return []string{}
	}
	tc := c.byIndex[index]
	// WithChanges rejects a name that is both updated and deleted, so tc.versions and
	// tc.deleted share no name.
	names := make([]string, 0, len(tc.versions)+len(tc.deleted))
	for name := range tc.versions {
		names = append(names, name)
	}
	return append(names, uniqueNames(tc.deleted)...)
}

// changedNames returns the names of typeURL that differ between prev and s, and true. It
// returns false if the cache cannot prove a diff:
//   - prev is nil or is s.
//   - prev or s does not own its VersionMap.
//   - s is a struct copy that still shares the delta state of the original.
//
// ref must be the value that s.deltaRef returned, and prevRef must be the value that
// prev.deltaRef returned. The caller must hold the lock of the cache exclusively.
//
// The function stores its result in s, so all nodes that move from prev to s share one
// diff, and a result of false is not computed again. If WithChanges made s from prev and
// the VersionMap of s was built from prev, the diff comes from the changes and costs O(m).
// Otherwise the function compares the two VersionMaps, which costs O(n).
//
// A struct copy of a snapshot shares the VersionMap and the changes of the original. The
// copy does not own that VersionMap, so a move to or from the copy has no diff. If the
// caller sets the VersionMap of the copy to nil, the cache builds a new VersionMap for the
// copy, and the copy can have a diff.
func (s *Snapshot) changedNames(ref any, prev *Snapshot, prevRef any, typeURL string) ([]string, bool) {
	if prev == nil || prevRef == nil || prev == s {
		return nil, false
	}
	// The state of a struct copy belongs to the original. ref is the value that
	// s.deltaRef returned, so s.delta.ref equals ref only when s owns the state.
	if ref == nil || s.delta == nil || s.delta.ref != ref {
		return nil, false
	}
	if d := s.delta.storedDiff(prevRef); d != nil {
		if names, ok := d.names[typeURL]; ok {
			return names, names != nil
		}
	}

	var names []string
	switch {
	case !prev.ownsVersionMap() || !s.ownsVersionMap():
		// No diff. The nil names record this.
	case s.changes != nil && s.origin.builtFrom == weak.Make(prev):
		// The build of the VersionMap from prev checked that prev is the parent in the
		// changes, and that the resources of s did not change after WithChanges.
		names = s.changes.namesOf(typeURL)
	default:
		names = diffVersions(prev.VersionMap[typeURL], s.VersionMap[typeURL])
	}
	s.delta.storeDiff(prevRef, typeURL, names)
	return names, names != nil
}

// diffVersions returns the names that have different versions in a and b, or that are in
// only one of them. The result is not nil.
func diffVersions(a, b map[string]string) []string {
	names := []string{}
	for name, v := range a {
		if bv, ok := b[name]; !ok || bv != v {
			names = append(names, name)
		}
	}
	for name := range b {
		if _, ok := a[name]; !ok {
			names = append(names, name)
		}
	}
	return names
}

// asSnapshotRef returns v as a snapshotRef. It returns false if v is nil or has another
// type.
func asSnapshotRef(v any) (snapshotRef, bool) {
	ref, ok := v.(snapshotRef)
	return ref, ok
}

// snapshotChanges describes how a snapshot that WithChanges returns differs from its
// parent. It does not change after WithChanges returns.
type snapshotChanges struct {
	// parent is the snapshot that WithChanges was called on. The reference is weak, so a
	// derived snapshot does not keep its parent in memory.
	parent weak.Pointer[Snapshot]
	// byIndex holds the changes of each changed type, at the position of the type in
	// Resources. An entry is nil for a type that WithChanges did not change.
	byIndex [types.UnknownType]*typeChanges
}

// typeChanges describes how a derived snapshot differs from its parent in one type.
type typeChanges struct {
	// typeURL is the type URL of the changed resources.
	typeURL string
	// resources is the Resources value that WithChanges built for the type.
	// SetSnapshot builds the VersionMap from the VersionMap of the parent only while the
	// derived snapshot still holds this Items map and this Version.
	resources Resources
	// versions holds the delta version of each updated resource, by name.
	versions map[string]string
	// marshaled holds the marshaled bytes of each updated resource, by name.
	marshaled map[string][]byte
	// deleted holds a copy of the Delete names that WithChanges received.
	deleted []string
}

// sameItems reports whether a and b are the same map object, or are both nil. Two
// live maps have the same address only if they are the same map. The caller keeps a
// and b live during the comparison, so the result is reliable.
func sameItems(a, b map[string]types.ResourceWithTTL) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// sameResources reports whether a and b have the same Version and the same Items map
// object.
func sameResources(a, b Resources) bool {
	return a.Version == b.Version && sameItems(a.Items, b.Items)
}

// ChangeSet holds the changes to one resource type for Snapshot.WithChanges.
// WithChanges takes a map from resource type to ChangeSet.
type ChangeSet struct {
	// Version is the new version of the resource type. It must not be empty.
	// For a state-of-the-world stream, the cache compares Version with the
	// version in the request of the client. Use a new Version for each change
	// to the resource type.
	//
	// A ChangeSet that holds only a Version is valid. The state-of-the-world
	// watches of the type then get a response, under the same conditions as
	// for any new Version. Delta watches get nothing.
	Version string

	// Resources holds the resources that have no TTL, to add or replace.
	// A resource replaces the whole resource of the same name. WithChanges
	// marshals and hashes each resource to compute its delta version.
	//
	// Do not change a resource after you put it in a ChangeSet. The new
	// snapshot holds the resource. A snapshot that WithChanges derives from
	// the new snapshot shares the resource until a ChangeSet replaces or
	// deletes it.
	Resources []types.Resource

	// ResourcesWithTTL holds the resources that have a TTL, to add or
	// replace. It follows the same rules as Resources. A name must not be in
	// both Resources and ResourcesWithTTL.
	ResourcesWithTTL []types.ResourceWithTTL

	// Delete holds the names of the resources to remove. If the snapshot that
	// you call WithChanges on does not hold a name, WithChanges ignores the
	// name. A name in Delete must not also be in Resources or in
	// ResourcesWithTTL.
	Delete []string
}

// WithChanges, NewSnapshot, NewSnapshotWithTTLs, Snapshot.Consistent, and
// LinearCache.UpdateResource return these errors, or errors that wrap them, for invalid
// input. Use errors.Is to match them.
var (
	// ErrNilSnapshot means that a Snapshot is nil.
	ErrNilSnapshot = errors.New("nil snapshot")
	// ErrNoChanges means that the changes map of WithChanges is empty.
	ErrNoChanges = errors.New("no changes")
	// ErrUnknownType means that a type URL is not a known resource type.
	ErrUnknownType = errors.New("unknown resource type")
	// ErrEmptyVersion means that a ChangeSet has an empty Version.
	ErrEmptyVersion = errors.New("empty version")
	// ErrNilResource means that a resource is nil: in Resources or ResourcesWithTTL of a
	// ChangeSet, or in LinearCache.UpdateResource.
	ErrNilResource = errors.New("nil resource")
	// ErrDuplicateResource means that a name occurs two times in Resources, two times in
	// ResourcesWithTTL, or in both lists.
	ErrDuplicateResource = errors.New("duplicate resource")
	// ErrDeleteConflict means that a name is in Delete and also in Resources or in
	// ResourcesWithTTL.
	ErrDeleteConflict = errors.New("conflicting resource")
)

// WithChanges returns a new snapshot that is equal to s, except for the resource types in
// changes. For each type in changes, it applies the ChangeSet. It adds or replaces the
// resources by name, removes the names in Delete, and sets the version of the type to
// Version. A type that is not in changes keeps its resources and its version.
//
// WithChanges does not change s. The new snapshot shares with s the Items map of each type
// that is not in changes. It also shares the Items map of each type whose ChangeSet holds
// only a Version.
//
// Do not change a resource after you add it to a snapshot. Also, do not write to the
// Items maps of s or of the new snapshot, because the two snapshots share these maps.
//
// WithChanges marshals and hashes only the resources in the ChangeSets. All other
// resources keep the delta versions of s. Thus, delta clients do not receive a resource
// that was changed in place. The cache uses these versions only when all of these
// conditions are true:
//   - You set the new snapshot with SetSnapshot on a node whose current snapshot is s.
//   - The cache built the VersionMap of s. The cache builds the VersionMap when it creates
//     a delta watch for the node. It also builds the VersionMap when you set s while the
//     node has an open delta watch.
//   - The Resources of every type in the new snapshot are unchanged since WithChanges
//     returned.
//
// If a condition is false, the cache builds the VersionMap from all resources of all
// types, as it does for a snapshot from NewSnapshot. It never builds the VersionMap from s
// for only some of the types.
//
// Each error for invalid input is one exported error, or wraps one, so you can match it
// with errors.Is. WithChanges returns an error in these cases:
//   - s is nil: ErrNilSnapshot.
//   - changes is empty: ErrNoChanges.
//   - A type is not a known resource type: ErrUnknownType.
//   - The Version of a ChangeSet is empty: ErrEmptyVersion.
//   - A resource is nil: ErrNilResource.
//   - A name occurs two times in Resources, or two times in ResourcesWithTTL, or is in both
//     lists: ErrDuplicateResource.
//   - A name is in Delete and also in Resources or in ResourcesWithTTL: ErrDeleteConflict.
//   - A resource does not marshal: an error that wraps the error from the protobuf library.
//
// A name that occurs two times in Delete is valid. WithChanges checks the types in sorted
// order of type URL, and the names in sorted order. So one input always gives the same
// error. As with NewSnapshot, the caller must make sure that the resources are consistent.
//
// When you set a snapshot, a state-of-the-world watch gets a response only if the version
// of its type differs from the version in the request. If a ChangeSet adds or updates an
// EDS Cluster whose ClusterLoadAssignment the client holds, also give
// resource.EndpointType a new Version. The "Update part of a snapshot" section of
// docs/cache.md gives the conditions for this rule, and the other rules for callers.
func (s *Snapshot) WithChanges(changes map[resource.Type]ChangeSet) (*Snapshot, error) {
	if s == nil {
		return nil, ErrNilSnapshot
	}
	if len(changes) == 0 {
		return nil, ErrNoChanges
	}

	checked := make([]checkedChangeSet, 0, len(changes))
	for _, typeURL := range slices.Sorted(maps.Keys(changes)) {
		index := GetResponseType(typeURL)
		if index == types.UnknownType {
			return nil, fmt.Errorf("%w: %s", ErrUnknownType, typeURL)
		}
		cs := changes[typeURL]
		if err := cs.validate(); err != nil {
			return nil, fmt.Errorf("type %s: %w", typeURL, err)
		}
		checked = append(checked, checkedChangeSet{typeURL: typeURL, index: index, changeSet: cs})
	}

	derived := &Snapshot{Resources: s.Resources, changes: &snapshotChanges{parent: weak.Make(s)}}
	for _, set := range checked {
		tc, err := s.deriveType(set)
		if err != nil {
			return nil, fmt.Errorf("type %s: %w", set.typeURL, err)
		}
		derived.changes.byIndex[set.index] = tc
		derived.Resources[set.index] = tc.resources
	}
	return derived, nil
}

// checkedChangeSet is the ChangeSet of one type that WithChanges checked. index is the
// position of the type in Resources.
type checkedChangeSet struct {
	typeURL   resource.Type
	index     types.ResponseType
	changeSet ChangeSet
}

// validate returns an error if c does not follow a rule that WithChanges states. It checks
// the names in sorted order.
func (c ChangeSet) validate() error {
	if c.Version == "" {
		return ErrEmptyVersion
	}

	// Each name has a count in Resources, a count in ResourcesWithTTL, and a flag for Delete.
	type uses struct {
		plain, withTTL int
		deleted        bool
	}
	byName := make(map[string]*uses, len(c.Resources)+len(c.ResourcesWithTTL)+len(c.Delete))
	use := func(name string) *uses {
		u := byName[name]
		if u == nil {
			u = &uses{}
			byName[name] = u
		}
		return u
	}
	for i, r := range c.Resources {
		if r == nil {
			return fmt.Errorf("%w: index %d of Resources", ErrNilResource, i)
		}
		use(GetResourceName(r)).plain++
	}
	for i, r := range c.ResourcesWithTTL {
		if r.Resource == nil {
			return fmt.Errorf("%w: index %d of ResourcesWithTTL", ErrNilResource, i)
		}
		use(GetResourceName(r.Resource)).withTTL++
	}
	for _, name := range c.Delete {
		use(name).deleted = true
	}

	for _, name := range slices.Sorted(maps.Keys(byName)) {
		u := byName[name]
		switch {
		case u.plain > 1:
			return fmt.Errorf("%w %q: two times in Resources", ErrDuplicateResource, name)
		case u.withTTL > 1:
			return fmt.Errorf("%w %q: two times in ResourcesWithTTL", ErrDuplicateResource, name)
		case u.plain > 0 && u.withTTL > 0:
			return fmt.Errorf("%w %q: in Resources and ResourcesWithTTL", ErrDuplicateResource, name)
		case u.deleted && (u.plain > 0 || u.withTTL > 0):
			return fmt.Errorf("%w %q: in Delete and in Resources or ResourcesWithTTL", ErrDeleteConflict, name)
		}
	}
	return nil
}

// deriveType returns the changes of one type. It clones the Items map of s for the type,
// applies the ChangeSet to the clone, and hashes each updated resource. A ChangeSet with
// no resources and no names to delete keeps the Items map of s. The function does not
// write to s.
func (s *Snapshot) deriveType(set checkedChangeSet) (*typeChanges, error) {
	c := set.changeSet
	updated := len(c.Resources) + len(c.ResourcesWithTTL)
	tc := &typeChanges{
		typeURL:   set.typeURL,
		versions:  make(map[string]string, updated),
		marshaled: make(map[string][]byte, updated),
		deleted:   slices.Clone(c.Delete),
	}
	items := s.Resources[set.index].Items
	if updated > 0 || len(c.Delete) > 0 {
		items = maps.Clone(items)
		if items == nil {
			items = make(map[string]types.ResourceWithTTL, updated)
		}
	}

	updates := make([]types.ResourceWithTTL, 0, updated)
	for _, r := range c.Resources {
		updates = append(updates, types.ResourceWithTTL{Resource: r})
	}
	updates = append(updates, c.ResourcesWithTTL...)
	for _, r := range updates {
		name := GetResourceName(r.Resource)
		v, marshaled, err := resourceVersion(r.Resource)
		if err != nil {
			return nil, fmt.Errorf("resource %q: %w", name, err)
		}
		tc.versions[name] = v
		tc.marshaled[name] = marshaled
		items[name] = r
	}
	for _, name := range c.Delete {
		delete(items, name)
	}

	tc.resources = Resources{Version: c.Version, Items: items}
	return tc, nil
}

var _ ResourceSnapshot = &Snapshot{}

// NewSnapshot creates a snapshot from response types and a version.
// The resources map is keyed off the type URL of a resource, followed by the slice of resource objects.
func NewSnapshot(version string, resources map[resource.Type][]types.Resource) (*Snapshot, error) {
	out := Snapshot{}

	for typ, resource := range resources {
		index := GetResponseType(typ)
		if index == types.UnknownType {
			return nil, fmt.Errorf("%w: %s", ErrUnknownType, typ)
		}

		out.Resources[index] = NewResources(version, resource)
	}

	return &out, nil
}

// NewSnapshotWithTTLs creates a snapshot of ResourceWithTTLs.
// The resources map is keyed off the type URL of a resource, followed by the slice of resource objects.
func NewSnapshotWithTTLs(version string, resources map[resource.Type][]types.ResourceWithTTL) (*Snapshot, error) {
	out := Snapshot{}

	for typ, resource := range resources {
		index := GetResponseType(typ)
		if index == types.UnknownType {
			return nil, fmt.Errorf("%w: %s", ErrUnknownType, typ)
		}

		out.Resources[index] = NewResourcesWithTTL(version, resource)
	}

	return &out, nil
}

// Consistent check verifies that the dependent resources are exactly listed in the
// snapshot:
// - all EDS resources are listed by name in CDS resources
// - all SRDS/RDS resources are listed by name in LDS resources
// - all RDS resources are listed by name in SRDS resources
//
// Note that clusters and listeners are requested without name references, so
// Envoy will accept the snapshot list of clusters as-is even if it does not match
// all references found in xDS.
func (s *Snapshot) Consistent() error {
	if s == nil {
		return ErrNilSnapshot
	}

	referencedResources := GetAllResourceReferences(s.Resources)

	// Loop through each referenced resource.
	referencedResponseTypes := map[types.ResponseType]struct{}{
		types.Endpoint: {},
		types.Route:    {},
	}

	for idx, items := range s.Resources {
		// We only want to check resource types that are expected to be referenced by another resource type.
		// Basically, if the consistency relationship is modeled as a DAG, we only want
		// to check nodes that are expected to have edges pointing to it.
		responseType := types.ResponseType(idx)
		if _, ok := referencedResponseTypes[responseType]; ok {
			typeURL, err := GetResponseTypeURL(responseType)
			if err != nil {
				return err
			}
			referenceSet := referencedResources[typeURL]

			if len(referenceSet) != len(items.Items) {
				return fmt.Errorf("mismatched %q reference and resource lengths: len(%v) != %d",
					typeURL, referenceSet, len(items.Items))
			}

			// Check difference.
			if missing := difference(items.Items, referenceSet); len(missing) > 0 {
				return fmt.Errorf("inconsistent %q reference: missing resources %v", typeURL, missing)
			}
		}
	}

	return nil
}

// GetResources selects snapshot resources by type, returning the map of resources.
func (s *Snapshot) GetResources(typeURL resource.Type) map[string]types.Resource {
	resources := s.GetResourcesAndTTL(typeURL)
	if resources == nil {
		return nil
	}

	withoutTTL := make(map[string]types.Resource, len(resources))

	for k, v := range resources {
		withoutTTL[k] = v.Resource
	}

	return withoutTTL
}

// GetResourcesAndTTL selects snapshot resources by type, returning the map of resources and the associated TTL.
func (s *Snapshot) GetResourcesAndTTL(typeURL resource.Type) map[string]types.ResourceWithTTL {
	if s == nil {
		return nil
	}
	typ := GetResponseType(typeURL)
	if typ == types.UnknownType {
		return nil
	}
	return s.Resources[typ].Items
}

// GetVersion returns the version for a resource type.
func (s *Snapshot) GetVersion(typeURL resource.Type) string {
	if s == nil {
		return ""
	}
	typ := GetResponseType(typeURL)
	if typ == types.UnknownType {
		return ""
	}
	return s.Resources[typ].Version
}

// GetVersionMap will return the internal version map of the currently applied snapshot.
func (s *Snapshot) GetVersionMap(typeURL string) map[string]string {
	return s.VersionMap[typeURL]
}

// resourceVersion returns the delta version of r and the marshaled bytes of r. The
// delta version is the hash of the marshaled bytes. Snapshots use this function for
// all delta versions.
func resourceVersion(r types.Resource) (version string, marshaled []byte, err error) {
	marshaled, err = MarshalResource(r)
	if err != nil {
		return "", nil, err
	}
	version = HashResource(marshaled)
	if version == "" {
		return "", nil, errors.New("failed to build resource version")
	}
	return version, marshaled, nil
}

// ConstructVersionMap will construct a version map based on the current state of a snapshot.
func (s *Snapshot) ConstructVersionMap() error {
	if s == nil {
		return errors.New("missing snapshot")
	}

	// The snapshot resources never change, so no need to ever rebuild.
	if s.VersionMap != nil {
		return nil
	}

	versionMap := make(map[string]map[string]string)
	marshaled := make(map[string]map[string][]byte)

	for i, resources := range s.Resources {
		typeURL, err := GetResponseTypeURL(types.ResponseType(i))
		if err != nil {
			return err
		}
		versions := make(map[string]string, len(resources.Items))
		versionMap[typeURL] = versions
		inherited := s.inheritedVersions[typeURL]

		for name, r := range resources.Items {
			if v, ok := inherited[name]; ok {
				versions[name] = v
				continue
			}

			v, marshaledResource, err := resourceVersion(r.Resource)
			if err != nil {
				return err
			}

			versions[name] = v
			if !s.keepMarshaled {
				continue
			}
			if marshaled[typeURL] == nil {
				marshaled[typeURL] = make(map[string][]byte)
			}
			marshaled[typeURL][name] = marshaledResource
		}
	}

	s.VersionMap = versionMap
	s.origin = versionMapOrigin{builtFor: weak.Make(s)}
	s.marshaled = marshaled
	s.inheritedVersions = nil

	return nil
}

// buildVersionMapFromParent builds the VersionMap of s from the VersionMap of prev.
// Then the cache marshals and hashes only the resources that WithChanges updated in s.
// The work is linear in the number of resources of each changed type.
//
// The function does this only when all of these conditions are true:
//   - s is from WithChanges, and prev is the parent of s.
//   - The cache built the VersionMap of prev.
//   - The Resources of s are unchanged since WithChanges returned. For each changed
//     type, the Items map and Version are the ones that WithChanges recorded. For each
//     other type, the Items map and Version are the same as in prev.
//
// If a condition is false, the function does nothing. The cache then builds the
// VersionMap from all resources, as it does for all snapshots.
//
// An unchanged by-value copy of s also satisfies these conditions. That is correct,
// because the copy has the same Resources as s. A by-value copy of prev is not the
// parent of s, so it does not satisfy them.
//
// Call this function only while you hold the lock of the cache that builds the
// VersionMap of prev, as SetSnapshot does. The lock prevents the cache from building
// the VersionMap of prev while this function reads it.
func (s *Snapshot) buildVersionMapFromParent(prev *Snapshot) {
	if s == nil || prev == nil || s.changes == nil || s.VersionMap != nil || prev.VersionMap == nil {
		return
	}
	changes := s.changes
	if changes.parent.Value() != prev {
		return
	}
	for i := range s.Resources {
		want := prev.Resources[i]
		if tc := changes.byIndex[i]; tc != nil {
			want = tc.resources
		}
		if !sameResources(s.Resources[i], want) {
			return
		}
	}

	// Set the versions of each changed type in a copy of the VersionMap of prev. If
	// versionsFrom returns false for one type, the function returns before it writes to s.
	versionMap := maps.Clone(prev.VersionMap)
	for i, tc := range changes.byIndex {
		if tc == nil {
			continue
		}
		versions, ok := tc.versionsFrom(prev, types.ResponseType(i))
		if !ok {
			return
		}
		versionMap[tc.typeURL] = versions
	}
	s.VersionMap = versionMap
	s.origin = versionMapOrigin{builtFor: weak.Make(s), builtFrom: weak.Make(prev)}

	if !s.keepMarshaled {
		return
	}
	// Keep only the marshaled bytes of the updated resources, as the full build does for
	// the resources that it hashes. The cache marshals other resources when a response
	// needs them. tc.marshaled does not change, so s can share it.
	s.marshaled = make(map[string]map[string][]byte)
	for _, tc := range changes.byIndex {
		if tc != nil {
			s.marshaled[tc.typeURL] = tc.marshaled
		}
	}
}

// versionsFrom builds the delta versions of the type of tc from the versions that prev
// holds, and returns them. index is the position of the type in Resources. It returns false
// if the VersionMap of prev is not correct for the Items map of tc. Each resource in that
// map must satisfy one of these conditions:
//   - It is the same object that prev holds under that name, and prev has a version
//     for it.
//   - It is an updated resource.
//
// If prev has no entry or a different object, then the Resources of prev were replaced
// after WithChanges. Then the caller must not use the VersionMap of prev. The function
// does not write to a map of prev.
func (tc *typeChanges) versionsFrom(prev *Snapshot, index types.ResponseType) (map[string]string, bool) {
	items := tc.resources.Items
	prevItems := prev.Resources[index].Items
	prevVersions := prev.VersionMap[tc.typeURL]
	for name, r := range items {
		if prevRes, ok := prevItems[name]; ok && prevRes.Resource == r.Resource {
			if _, ok := prevVersions[name]; !ok {
				return nil, false
			}
			continue
		}
		if _, updated := tc.versions[name]; !updated {
			return nil, false
		}
	}

	// Copy the versions of prev, remove the deleted names, and set the new versions.
	// maps.Clone copies all entries in one operation. This is faster than one insert for
	// each name.
	versions := maps.Clone(prevVersions)
	if versions == nil {
		versions = make(map[string]string, len(tc.versions))
	}
	for _, name := range tc.deleted {
		delete(versions, name)
	}
	maps.Copy(versions, tc.versions)
	// Each name in items is now in versions. If versions has more names, then the
	// VersionMap of prev has names that are not in the Resources of prev. Then the caller
	// must not use the VersionMap of prev.
	if len(versions) != len(items) {
		return nil, false
	}
	return versions, true
}

// inheritVersions records, for each resource that is the same object under the same
// name in prev, the version prev already computed, so ConstructVersionMap can skip
// encoding and hashing it. It relies on resources never being modified once they are
// part of a snapshot.
func (s *Snapshot) inheritVersions(prev *Snapshot) {
	if s == nil || prev == nil || s == prev || s.VersionMap != nil || prev.VersionMap == nil {
		return
	}

	for i, resources := range s.Resources {
		// Every index of Resources is a known type, so the lookup can't fail.
		typeURL, _ := GetResponseTypeURL(types.ResponseType(i))
		prevItems := prev.Resources[i].Items
		prevVersions := prev.VersionMap[typeURL]
		if len(prevItems) == 0 || len(prevVersions) == 0 {
			continue
		}

		for name, r := range resources.Items {
			prevRes, sameName := prevItems[name]
			v, hasVersion := prevVersions[name]
			if !sameName || !hasVersion || prevRes.Resource != r.Resource {
				continue
			}
			if s.inheritedVersions == nil {
				s.inheritedVersions = make(map[string]map[string]string)
			}
			if s.inheritedVersions[typeURL] == nil {
				s.inheritedVersions[typeURL] = make(map[string]string)
			}
			s.inheritedVersions[typeURL][name] = v
		}
	}
}

// getMarshaledResource returns the bytes encoded for name while building the version
// map, if any.
func (s *Snapshot) getMarshaledResource(typeURL, name string) []byte {
	return s.marshaled[typeURL][name]
}
