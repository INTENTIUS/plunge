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

package deploy

import (
	"context"
	"sync"

	pkgresource "github.com/pulumi/pulumi/pkg/v3/resource"
	"github.com/pulumi/pulumi/pkg/v3/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/diag"
	sdkproviders "github.com/pulumi/pulumi/sdk/v3/go/common/providers"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/result"
)

// The update vet (INTENTIUS/plunge#86). An update writes the injected markers over whatever the live object's tags
// hold, so Target.UpdateVetter is asked about every in-place update of a custom, non-provider resource before the
// update step exists, and may refuse the run. It is nil for every upstream backend.

// UpdateVetter vets an in-place update a run is about to make.
type UpdateVetter interface {
	// VetUpdate returns an error refusing the run when req's object is not this stack's to update.
	VetUpdate(ctx context.Context, req UpdateVetRequest) error
}

// UpdateVetRequest is one update, as the step generator is about to make it.
type UpdateVetRequest struct {
	// Old is the state the update starts from. Its URN is the resource's previous one when an alias renames it.
	Old *pkgresource.State
	// New is the state the update is to reach; its inputs have been through the marker injector.
	New *pkgresource.State
	// Aliases are the URNs the program says the resource had before.
	Aliases []resource.URN
	// Provider is the plugin that manages the resource, nil when it could not be loaded.
	Provider plugin.Provider
	// Refreshed reports that this run read Old's outputs from the live object.
	Refreshed bool
	DryRun    bool
}

// plungeRefreshed is the set of states whose outputs this run's refresh read from the live object, by identity.
type plungeRefreshed struct{ states sync.Map }

func (r *plungeRefreshed) add(res *pkgresource.State) { r.states.Store(res, struct{}{}) }

func (r *plungeRefreshed) has(res *pkgresource.State) bool {
	_, ok := r.states.Load(res)
	return ok
}

// vetPlungeUpdate is the step generator's call into Target.UpdateVetter, for an update it is about to make. A
// refusal is reported on the resource and returned as a bail, so no update step is generated.
func (sg *stepGenerator) vetPlungeUpdate(
	urn resource.URN, goal *pkgresource.Goal, old, new *pkgresource.State, prov plugin.Provider,
) error {
	target := sg.deployment.target
	if target == nil || target.UpdateVetter == nil || !new.Custom || sdkproviders.IsProviderType(new.Type) {
		return nil
	}
	ctx := context.Background()
	if sg.deployment.ctx != nil && sg.deployment.ctx.Base() != nil {
		ctx = sg.deployment.ctx.Base()
	}
	err := target.UpdateVetter.VetUpdate(ctx, UpdateVetRequest{
		Old:      old,
		New:      new,
		Aliases:  sg.generateAliases(goal.Name, goal.Type, goal.Parent, goal.Aliases),
		Provider: prov,
		// The update that follows an import starts from the state the import step just read.
		Refreshed: sg.deployment.plungeRefreshed.has(old) || sg.imports[urn],
		DryRun:    sg.deployment.opts.DryRun,
	})
	if err != nil {
		sg.deployment.Diag().Errorf(diag.Message(urn, "%s"), err.Error())
		return result.BailError(err)
	}
	return nil
}
