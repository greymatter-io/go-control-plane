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

	// marshaled holds the encoded bytes of resources, by type URL and name. A delta
	// response reads them, so it does not encode a resource again. getMarshaledResource
	// returns them only when the cache built the VersionMap for this snapshot.
	// WithChanges sets the bytes of the updated resources. ConstructVersionMap replaces
	// them. It keeps the bytes of all resources when keepMarshaled is set, and none
	// otherwise. buildVersionMapFromParent keeps the bytes of the updated resources when
	// keepMarshaled is set, and removes them otherwise.
	marshaled     map[string]map[string][]byte
	keepMarshaled bool

	// changes is set on a snapshot that WithChanges returns. It describes how the
	// snapshot differs from its parent. ConstructVersionMap sets it to nil.
	changes *snapshotChanges

	// versionMapOwner is the snapshot that the cache built VersionMap for. It is zero when
	// the caller set VersionMap. A struct copy holds the value of the original, so the
	// copy does not own the VersionMap.
	versionMapOwner weak.Pointer[Snapshot]

	// versionMapItems holds, for each type, the Items map that VersionMap describes. The cache code
	// writes VersionMap, versionMapOwner, and versionMapItems only in setVersionMap.
	versionMapItems [types.UnknownType]map[string]types.ResourceWithTTL

	// delta holds the delta state of this snapshot. Only the snapshot that owns the state
	// changes it. When the cache finds a struct copy, deltaRef gives the copy new state
	// first.
	delta *snapshotDeltaState
}

// snapshotRef is the returned snapshot value of a snapshot. It is comparable. It is the
// only type that the cache accepts from DeltaSubscription.ReturnedSnapshot. The weak
// pointer does not keep the snapshot in memory.
type snapshotRef struct{ p weak.Pointer[Snapshot] }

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

// setVersionMap sets VersionMap to versionMap. It records that the cache built the map for
// s, and for the Items map of each type that s holds now.
func (s *Snapshot) setVersionMap(versionMap map[string]map[string]string) {
	s.VersionMap = versionMap
	s.versionMapOwner = weak.Make(s)
	for i := range s.Resources {
		s.versionMapItems[i] = s.Resources[i].Items
	}
}

// ownsVersionMap reports whether the cache built the VersionMap of s for s. A struct
// copy of a snapshot does not own the VersionMap that it shares with the original. A
// snapshot whose caller set the VersionMap does not own it either.
func (s *Snapshot) ownsVersionMap() bool {
	return s.VersionMap != nil && s.versionMapOwner == weak.Make(s)
}

// versionMapDescribesItems reports whether s holds, for each type, the Items map that the
// VersionMap of s describes. It is false when the Resources of a type in s were replaced
// after the cache built the VersionMap.
func (s *Snapshot) versionMapDescribesItems() bool {
	for i := range s.Resources {
		if !sameItems(s.Resources[i].Items, s.versionMapItems[i]) {
			return false
		}
	}
	return true
}

// versionMapBuiltFrom reports whether the cache built the VersionMap of s from the
// VersionMap of prev. The build checked that prev is the parent of s. It also checked
// that the Resources of s did not change after WithChanges returned. ConstructVersionMap
// sets changes to nil, so a VersionMap that the cache built from all resources gives false.
func (s *Snapshot) versionMapBuiltFrom(prev *Snapshot) bool {
	return s.ownsVersionMap() && s.changes != nil && s.changes.parent == weak.Make(prev)
}

// findOrAddDiff returns the diff from the snapshot that prevRef identifies. If the state
// has none, it adds an empty diff and returns it. Before it adds a diff, it removes the
// oldest diff when the state holds maxSnapshotDiffs diffs.
func (st *snapshotDeltaState) findOrAddDiff(prevRef any) *snapshotDiff {
	for i := range st.diffs {
		if st.diffs[i].prev == prevRef {
			return &st.diffs[i]
		}
	}
	if len(st.diffs) >= maxSnapshotDiffs {
		st.diffs = slices.Delete(st.diffs, 0, 1)
	}
	st.diffs = append(st.diffs, snapshotDiff{prev: prevRef, names: make(map[string][]string, 1)})
	return &st.diffs[len(st.diffs)-1]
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
// The function stores its result in s. So all nodes that move from prev to s share one
// diff, and the function does not compute a result of false again. If the cache built the
// VersionMap of s from prev, the diff comes from the changes and costs O(m). Otherwise the
// function compares the two VersionMaps, which costs O(n).
//
// A struct copy of a snapshot shares the VersionMap and the changes of the original. The
// copy does not own that VersionMap, so a move to or from the copy has no diff. If the
// caller sets the VersionMap of the copy to nil, the cache builds a new VersionMap for
// the copy. Then the copy can have a diff.
func (s *Snapshot) changedNames(ref any, prev *Snapshot, prevRef any, typeURL string) ([]string, bool) {
	if prev == nil || prevRef == nil || prev == s {
		return nil, false
	}
	// The state of a struct copy belongs to the original. ref is the value that
	// s.deltaRef returned, so s.delta.ref equals ref only when s owns the state.
	if ref == nil || s.delta == nil || s.delta.ref != ref {
		return nil, false
	}
	d := s.delta.findOrAddDiff(prevRef)
	if names, ok := d.names[typeURL]; ok {
		return names, names != nil
	}

	var names []string
	switch {
	case !prev.ownsVersionMap() || !s.ownsVersionMap():
		// No diff. The nil names record this.
	case s.versionMapBuiltFrom(prev):
		// An unknown type or a type that the changes do not touch has no names.
		names = []string{}
		if index := GetResponseType(typeURL); index != types.UnknownType && s.changes.byIndex[index] != nil {
			names = s.changes.byIndex[index].names
		}
	default:
		names = diffVersions(prev.VersionMap[typeURL], s.VersionMap[typeURL])
	}
	d.names[typeURL] = names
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
	// names holds every name that the ChangeSet updates or deletes, each name once. A name
	// is never both updated and deleted.
	names []string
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

// WithChanges, NewSnapshot, NewSnapshotWithTTLs, Snapshot.Consistent,
// Snapshot.ConstructVersionMap, and LinearCache.UpdateResource return these errors, or
// errors that wrap them, for invalid input. Use errors.Is to match them.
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
//     node has an open delta watch. The Items map of each type of s is the map that the
//     cache built the VersionMap for.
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
// order of type URL. For each type, it checks the entries in slice order: Resources, then
// ResourcesWithTTL, then Delete. So one input always gives the same error. As with
// NewSnapshot, the caller must make sure that the resources are consistent.
//
// When you set a snapshot, a state-of-the-world watch gets a response only if the version
// of its type differs from the version in the request. If a ChangeSet adds or updates an
// EDS Cluster whose ClusterLoadAssignment the client holds, also give
// resource.EndpointType a new Version. The "Update part of a snapshot" section of
// docs/cache.md gives the rules for callers.
func (s *Snapshot) WithChanges(changes map[resource.Type]ChangeSet) (*Snapshot, error) {
	if s == nil {
		return nil, ErrNilSnapshot
	}
	if len(changes) == 0 {
		return nil, ErrNoChanges
	}

	derived := &Snapshot{
		Resources: s.Resources,
		changes:   &snapshotChanges{parent: weak.Make(s)},
		marshaled: make(map[string]map[string][]byte, len(changes)),
	}
	for _, typeURL := range slices.Sorted(maps.Keys(changes)) {
		index := GetResponseType(typeURL)
		if index == types.UnknownType {
			return nil, fmt.Errorf("%w: %s", ErrUnknownType, typeURL)
		}
		cs := changes[typeURL]
		tc, marshaled, err := cs.apply(s.Resources[index], typeURL)
		if err != nil {
			return nil, fmt.Errorf("type %s: %w", typeURL, err)
		}
		derived.marshaled[typeURL] = marshaled
		derived.changes.byIndex[index] = tc
		derived.Resources[index] = tc.resources
	}
	return derived, nil
}

// apply checks c and applies it to parent, the Resources of one type, in one pass. It
// returns the changes of the type and the marshaled bytes of each updated resource, by
// name. It checks Resources, then ResourcesWithTTL, then Delete, each in slice order. It
// returns the first error that it finds.
//
// The function clones the Items map of parent. In the clone, it writes the updated
// resources and removes the deleted names. It hashes each updated resource. A ChangeSet
// that has no resources and no names to delete keeps the Items map of parent. The function
// does not write to parent.
func (c ChangeSet) apply(parent Resources, typeURL resource.Type) (*typeChanges, map[string][]byte, error) {
	if c.Version == "" {
		return nil, nil, ErrEmptyVersion
	}

	updateCount := len(c.Resources) + len(c.ResourcesWithTTL)
	tc := &typeChanges{
		typeURL:  typeURL,
		versions: make(map[string]string, updateCount),
		names:    make([]string, 0, updateCount+len(c.Delete)),
	}
	marshaled := make(map[string][]byte, updateCount)
	items := parent.Items
	if updateCount > 0 || len(c.Delete) > 0 {
		items = maps.Clone(items)
		if items == nil {
			items = make(map[string]types.ResourceWithTTL, updateCount)
		}
	}

	// add hashes r. It records the version and the bytes of r under name, and writes r to
	// items.
	add := func(name string, r types.ResourceWithTTL) error {
		v, b, err := resourceVersion(r.Resource)
		if err != nil {
			return fmt.Errorf("resource %q: %w", name, err)
		}
		tc.versions[name] = v
		marshaled[name] = b
		tc.names = append(tc.names, name)
		items[name] = r
		return nil
	}
	for i, r := range c.Resources {
		if r == nil {
			return nil, nil, fmt.Errorf("%w: index %d of Resources", ErrNilResource, i)
		}
		name := GetResourceName(r)
		if _, dup := tc.versions[name]; dup {
			return nil, nil, fmt.Errorf("%w %q: two times in Resources", ErrDuplicateResource, name)
		}
		if err := add(name, types.ResourceWithTTL{Resource: r}); err != nil {
			return nil, nil, err
		}
	}
	for i, r := range c.ResourcesWithTTL {
		if r.Resource == nil {
			return nil, nil, fmt.Errorf("%w: index %d of ResourcesWithTTL", ErrNilResource, i)
		}
		name := GetResourceName(r.Resource)
		if _, dup := tc.versions[name]; dup {
			// The version comes from Resources or from an earlier entry of ResourcesWithTTL.
			if slices.ContainsFunc(c.Resources, func(res types.Resource) bool { return GetResourceName(res) == name }) {
				return nil, nil, fmt.Errorf("%w %q: in Resources and ResourcesWithTTL", ErrDuplicateResource, name)
			}
			return nil, nil, fmt.Errorf("%w %q: two times in ResourcesWithTTL", ErrDuplicateResource, name)
		}
		if err := add(name, r); err != nil {
			return nil, nil, err
		}
	}
	for _, name := range c.Delete {
		if _, updated := tc.versions[name]; updated {
			return nil, nil, fmt.Errorf("%w %q: in Delete and in Resources or ResourcesWithTTL", ErrDeleteConflict, name)
		}
		delete(items, name)
	}
	tc.names = append(tc.names, uniqueNames(c.Delete)...)

	tc.resources = Resources{Version: c.Version, Items: items}
	return tc, marshaled, nil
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
	return HashResource(marshaled), marshaled, nil
}

// ConstructVersionMap builds VersionMap from all resources of s. It does nothing if
// VersionMap is set. It returns ErrNilSnapshot if s is nil. When it builds the VersionMap,
// it replaces the marshaled bytes of s. It keeps the bytes of all resources when the
// cache set keepMarshaled, and none otherwise.
func (s *Snapshot) ConstructVersionMap() error {
	if s == nil {
		return ErrNilSnapshot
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

	s.setVersionMap(versionMap)
	s.marshaled = marshaled
	s.inheritedVersions = nil
	// The VersionMap now comes from all resources, not from a parent. A nil value makes
	// versionMapBuiltFrom return false.
	s.changes = nil

	return nil
}

// buildVersionMapFromParent builds the VersionMap of s from the VersionMap of prev.
// Then the cache marshals and hashes only the resources that WithChanges updated in s.
// The work is linear in the number of resources of each changed type.
//
// The function does this only when all of these conditions are true:
//   - s is from WithChanges, and prev is the parent of s.
//   - The cache built the VersionMap of prev, and the Items map of each type of prev is
//     the map that the VersionMap describes.
//   - The Resources of s are unchanged since WithChanges returned. For each changed
//     type, the Items map and Version are the ones that WithChanges recorded. For each
//     other type, the Items map and Version are the same as in prev.
//
// The function returns true if it built the VersionMap. If a condition is false, the
// function does nothing and returns false. The cache then builds the VersionMap from all
// resources, as it does for all snapshots.
//
// An unchanged by-value copy of s also satisfies these conditions. That is correct,
// because the copy has the same Resources as s. A by-value copy of prev is not the
// parent of s, so it does not satisfy them.
//
// Call this function only while you hold the lock of the cache that builds the
// VersionMap of prev, as SetSnapshot does. The lock prevents the cache from building
// the VersionMap of prev while this function reads it.
func (s *Snapshot) buildVersionMapFromParent(prev *Snapshot) bool {
	if s == nil || prev == nil || s.changes == nil || s.VersionMap != nil || prev.VersionMap == nil {
		return false
	}
	if !prev.versionMapDescribesItems() {
		return false
	}
	changes := s.changes
	if changes.parent.Value() != prev {
		return false
	}
	for i := range s.Resources {
		want := prev.Resources[i]
		if tc := changes.byIndex[i]; tc != nil {
			want = tc.resources
		}
		if !sameResources(s.Resources[i], want) {
			return false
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
			return false
		}
		versionMap[tc.typeURL] = versions
	}
	s.setVersionMap(versionMap)

	// The check of the Resources above proves that s holds the updated resources that the
	// marshaled bytes encode. With keepMarshaled, s keeps only these bytes, as the full build
	// keeps the bytes of the resources that it hashes. The cache marshals other resources
	// when a response needs them.
	if !s.keepMarshaled {
		s.marshaled = nil
	}
	return true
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
		if holdsResource(prevItems, name, r.Resource) {
			if _, ok := prevVersions[name]; !ok {
				return nil, false
			}
			continue
		}
		if _, updated := tc.versions[name]; !updated {
			return nil, false
		}
	}

	// Copy the versions of prev, remove the updated and deleted names, and set the new
	// versions.
	// maps.Clone copies all entries in one operation. This is faster than one insert for
	// each name.
	versions := maps.Clone(prevVersions)
	if versions == nil {
		versions = make(map[string]string, len(tc.versions))
	}
	for _, name := range tc.names {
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

// holdsResource reports whether items holds r under name, as the same object.
func holdsResource(items map[string]types.ResourceWithTTL, name string, r types.Resource) bool {
	held, ok := items[name]
	return ok && held.Resource == r
}

// inheritVersions records, for each resource that is the same object under the same
// name in prev, the version prev already computed, so ConstructVersionMap can skip
// encoding and hashing it. It relies on resources never being modified once they are
// part of a snapshot.
func (s *Snapshot) inheritVersions(prev *Snapshot) {
	if prev == nil || s == prev || s.VersionMap != nil || prev.VersionMap == nil {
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
			v, hasVersion := prevVersions[name]
			if !hasVersion || !holdsResource(prevItems, name, r.Resource) {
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

// getMarshaledResource returns the encoded bytes that s holds for name, or nil. It returns
// nil unless the cache built the VersionMap for s. Then ConstructVersionMap encoded the
// bytes, or buildVersionMapFromParent checked that they match the resources of s. A
// VersionMap that the caller set, or that a struct copy shares, gives no such proof.
func (s *Snapshot) getMarshaledResource(typeURL, name string) []byte {
	if !s.ownsVersionMap() {
		return nil
	}
	return s.marshaled[typeURL][name]
}
