// Copyright 2026, Pulumi Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package plunge

// The update vet (INTENTIUS/plunge#86): deploy.UpdateVetter for the plunge backend. An update writes this stack's
// markers onto the live object, so before the update step exists the object's own markers are read, off the
// refreshed outputs or, when this run did not refresh it, by one Read:
//
//   - A marker naming another stack, or another resource of this one, refuses the run.
//   - No marker lets the update go ahead, and the update writes this stack's: that is how an adopted stack is first
//     marked, and how stripped tags are restored. It differs from the delete vet, where an unmarked object is
//     refused because a delete cannot be put right afterwards.
//   - A renamed resource still carries the markers of the URN its record or its aliases name, and is this resource's.
//   - A record-owned type has no marker to read or write, so it is updated on its record's word.

import (
	"context"
	"errors"
	"fmt"

	"github.com/pulumi/pulumi/pkg/v3/backend/plunge/markers"
	"github.com/pulumi/pulumi/pkg/v3/resource/deploy"
	"github.com/pulumi/pulumi/pkg/v3/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/tokens"
)

// UpdateRefusedError refuses a run that would update an object whose live marker names another owner.
type UpdateRefusedError struct {
	URN  resource.URN
	ID   resource.ID
	Type tokens.Type
	// Record is the key of the record that names the object.
	Record string
	// Marker is the stack the live object's marker names, as written (a digest for the label encoding); empty when
	// the marker could not be read.
	Marker string
	// Detail says what was wrong.
	Detail string
}

func (e *UpdateRefusedError) Error() string {
	return fmt.Sprintf("plunge refuses to update %s (ID %s): %s; its record is %s. The object was not changed",
		e.URN, e.ID, e.Detail, e.Record)
}

// updateVetter is deploy.UpdateVetter over one run's records.
type updateVetter struct {
	catalog *catalog
	keys    stackKeys
	owners  map[resource.URN]*ownershipEntry
}

var _ deploy.UpdateVetter = (*updateVetter)(nil)

func newUpdateVetter(c *catalog, l *loaded) *updateVetter {
	keys, owners := recordedOwners(l)
	return &updateVetter{catalog: c, keys: keys, owners: owners}
}

// VetUpdate implements deploy.UpdateVetter.
func (v *updateVetter) VetUpdate(ctx context.Context, req deploy.UpdateVetRequest) error {
	old, urn := req.Old, req.New.URN
	refusal := &UpdateRefusedError{URN: urn, ID: old.ID, Type: req.New.Type, Record: v.keys.resource(old.URN)}

	entry := v.owners[old.URN]
	marked := entry != nil && entry.By == OwnershipMarker
	info := v.catalog.lookup(ctx, req.Provider, req.New.Type)
	if info.Family == FamilyAzureNative && info.azureNativeFallback {
		if _, ok := req.New.Inputs[resource.PropertyKey(info.Property)]; ok || marked {
			info.Shape, info.Reason = ShapeMap, ""
		}
	}
	if owned, reason := recordOwned(info); owned {
		if !marked {
			return nil
		}
		refusal.Detail = unlocatedMarkers(req.New.Type, reason)
		return refusal
	}

	want, err := markers.For(urn, info.Encoding())
	if err != nil {
		refusal.Detail = err.Error()
		return refusal
	}

	outputs := old.Outputs
	if !req.Refreshed {
		if req.Provider == nil {
			refusal.Detail = "its provider is not loaded, so plunge cannot read the live object's marker"
			return refusal
		}
		outputs, err = readLive(ctx, req.Provider, old)
		// An unhealthy object still reads back with its tags, and an update is what repairs it.
		_, unhealthy := errors.AsType[*plugin.InitError](err)
		if err != nil && (outputs == nil || !unhealthy) {
			refusal.Detail = fmt.Sprintf("plunge could not read the live object to check its marker: %v", err)
			return refusal
		}
	}

	tags := tagsOf(outputs, info)
	if markers.Carries(tags, want) {
		return nil
	}
	stack, named, has := markers.Owner(tags)
	switch {
	case !has:
		return nil
	case stack != want[markers.TagStack]:
		refusal.Marker = stack
		refusal.Detail = fmt.Sprintf("its live object's %s marker names the stack %q, not this stack's %q, and the "+
			"update would write this stack's markers over that stack's. If the object is no longer this stack's, "+
			"take the resource out of the program and remove its record with `plunge state delete '%s'`",
			markers.TagStack, stack, want[markers.TagStack], old.URN)
		return refusal
	case named == "":
		// This stack's object with its resource marker stripped: it names no other resource.
		return nil
	}
	for _, prior := range append([]resource.URN{old.URN}, req.Aliases...) {
		if prior.Stack() != urn.Stack() || prior.Project() != urn.Project() {
			continue
		}
		if was, err := markers.For(prior, info.Encoding()); err == nil && markers.Carries(tags, was) {
			return nil
		}
	}
	refusal.Marker = stack
	refusal.Detail = fmt.Sprintf("its live object's markers name this stack but another resource (%s %q), and the "+
		"update would write over them. If this resource was renamed from that one, add the old URN to its `aliases`",
		markers.TagURN, named)
	return refusal
}
