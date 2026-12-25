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

package lifecycletest

// Tests for the update-vet seam the plunge record backend sets on deploy.Target (INTENTIUS/plunge#86):
// Target.UpdateVetter is asked about every in-place update before its step exists, and a refusal stops the run.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/blang/semver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	. "github.com/pulumi/pulumi/pkg/v3/engine"
	lt "github.com/pulumi/pulumi/pkg/v3/engine/lifecycletest/framework"
	"github.com/pulumi/pulumi/pkg/v3/resource/deploy"
	"github.com/pulumi/pulumi/pkg/v3/resource/deploy/deploytest"
	"github.com/pulumi/pulumi/pkg/v3/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
)

// updateVetter records what it is asked about and refuses when refuse is set.
type updateVetter struct {
	mu     sync.Mutex
	asked  []deploy.UpdateVetRequest
	refuse bool
}

func (v *updateVetter) VetUpdate(_ context.Context, req deploy.UpdateVetRequest) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.asked = append(v.asked, req)
	if v.refuse {
		return errors.New("the live marker names another stack")
	}
	return nil
}

func TestPlungeUpdateVetterSeesUpdates(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		foo             string
		refuse, refresh bool
		initError       bool
		asked           int
	}{
		{name: "unchanged", foo: "a"},
		{name: "changed", foo: "b", asked: 1},
		{name: "changed after a refresh", foo: "b", refresh: true, asked: 1},
		{name: "changed and refused", foo: "b", refuse: true, asked: 1},
		{name: "unchanged with init errors", foo: "a", initError: true, asked: 1},
		{name: "unchanged with init errors and refused", foo: "a", initError: true, refuse: true, asked: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			updates := 0
			loaders := []*deploytest.ProviderLoader{
				deploytest.NewProviderLoader("pkgA", semver.MustParse("1.0.0"), func() (plugin.Provider, error) {
					return &deploytest.Provider{
						UpdateF: func(_ context.Context, req plugin.UpdateRequest) (plugin.UpdateResponse, error) {
							mu.Lock()
							defer mu.Unlock()
							updates++
							return plugin.UpdateResponse{Properties: req.NewInputs, Status: resource.StatusOK}, nil
						},
						DiffF: func(_ context.Context, req plugin.DiffRequest) (plugin.DiffResult, error) {
							if req.OldInputs.Get("foo").Equals(req.NewInputs.Get("foo")) {
								return plugin.DiffResult{Changes: plugin.DiffNone}, nil
							}
							return plugin.DiffResult{Changes: plugin.DiffSome}, nil
						},
					}, nil
				}),
			}
			foo := "a"
			programF := deploytest.NewLanguageRuntimeF(func(_ plugin.RunInfo, monitor *deploytest.ResourceMonitor) error {
				_, err := monitor.RegisterResource("pkgA:m:typA", "resA", true, deploytest.ResourceOptions{
					Inputs: resource.NewPropertyMapFromMap(map[string]any{"foo": foo}),
				})
				return err
			})
			hostF := deploytest.NewPluginHostF(nil, nil, programF, nil, nil, loaders...)
			p := &lt.TestPlan{Options: lt.TestUpdateOptions{T: t, HostF: hostF, SkipDisplayTests: true}}
			project := p.GetProject()
			snap, err := lt.TestOp(Update).RunStep(project, p.GetTarget(t, nil), p.Options, false, p.BackendClient,
				nil, "0")
			require.NoError(t, err)
			if tc.initError {
				for _, res := range snap.Resources {
					if res.URN.Name() == "resA" {
						res.InitErrors = []string{"not ready"}
					}
				}
			}

			foo = tc.foo
			vetter := &updateVetter{refuse: tc.refuse}
			target := p.GetTarget(t, snap)
			target.UpdateVetter = vetter
			opts := p.Options
			opts.Refresh = tc.refresh
			_, err = lt.TestOp(Update).RunStep(project, target, opts, false, p.BackendClient, nil, "1")

			require.Len(t, vetter.asked, tc.asked, "resA only, not its provider, and only when it is updated")
			for _, req := range vetter.asked {
				assert.Equal(t, "resA", req.New.URN.Name())
				assert.NotEmpty(t, req.Old.ID)
				require.NotNil(t, req.Provider)
				assert.Equal(t, tc.refresh, req.Refreshed)
			}
			if tc.refuse {
				require.Error(t, err)
				assert.Zero(t, updates, "a refusal comes before the update")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.asked, updates)
			}
		})
	}
}
