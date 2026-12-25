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

// The acceptance tests of INTENTIUS/plunge#86, on the fakes of importvet_test.go and deletevet_test.go: an update
// reads the live marker first, and never writes over another owner's.

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgresource "github.com/pulumi/pulumi/pkg/v3/resource"
	"github.com/pulumi/pulumi/pkg/v3/resource/deploy"
	"github.com/pulumi/pulumi/pkg/v3/resource/deploy/deploytest"
	"github.com/pulumi/pulumi/pkg/v3/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
)

func bucketRegs(team string) []liveRes {
	return []liveRes{{
		typ: bucketType, name: "logs",
		inputs: map[string]any{"bucket": "logs", "tags": map[string]any{"team": team}},
	}}
}

// createdLive runs the first `up` of regs, with markers, and returns the store.
func createdLive(t *testing.T, cloud *liveCloud, regs *[]liveRes) *countingStore {
	t.Helper()
	store := newCountingStore(t)
	_, err := run(t, store, liveHost(cloud, regs), runConfig{markers: true, vet: true, persist: true})
	require.NoError(t, err)
	cloud.resetReads()
	return store
}

const liveBucketID = resource.ID("logs-1")

// The update cases by live marker, in `up` and `preview`, with the marker read off the refresh, off a refresh
// through the program, and off the vet's own Read. An own-marker or unmarked object is updated and ends up with this
// stack's markers; another owner's object keeps the tags it had.
func TestUpdateFollowsTheLiveMarker(t *testing.T) {
	t.Parallel()

	incomplete := stackTags(t, "test", bucketType, "logs")
	delete(incomplete, "plunge-urn")
	for _, tc := range []struct {
		name    string
		live    map[string]string
		refused string
	}{
		{name: "own marker", live: stackTags(t, "test", bucketType, "logs")},
		{name: "no marker", live: map[string]string{"team": "a"}},
		{name: "own stack marker, resource marker stripped", live: incomplete},
		{name: "another stack", live: stackTags(t, "other", bucketType, "logs"), refused: `"test/other"`},
		{name: "another resource", live: stackTags(t, "test", bucketType, "elsewhere"), refused: "another resource"},
	} {
		for _, mode := range []struct {
			name  string
			cfg   runConfig
			reads int
		}{
			{"refresh", runConfig{refresh: true}, 1},
			{"run-program", runConfig{refresh: true, program: true}, 1},
			{"no refresh", runConfig{}, 1},
		} {
			for _, dryRun := range []bool{true, false} {
				name := tc.name + "/" + mode.name + "/up"
				if dryRun {
					name = tc.name + "/" + mode.name + "/preview"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()

					cloud := newLiveCloud()
					regs := bucketRegs("a")
					store := createdLive(t, cloud, &regs)
					cloud.retag(liveBucketID, tc.live)

					regs = bucketRegs("b")
					cfg := mode.cfg
					cfg.markers, cfg.vet, cfg.persist, cfg.dryRun = true, true, true, dryRun
					events, err := run(t, store, liveHost(cloud, &regs), cfg)
					assert.Equal(t, mode.reads, cloud.readCount(), "one read of the live object, whoever makes it")

					if tc.refused != "" {
						require.Error(t, err)
						msg := errorText(events)
						assert.Contains(t, msg, "plunge refuses to update "+string(bucketURN()))
						assert.Contains(t, msg, tc.refused)
						assert.Contains(t, msg, testKeys.resource(bucketURN()))
						assert.NotContains(t, opsFor(events, "logs"), deploy.OpUpdate)
						assert.Zero(t, cloud.updateCount(liveBucketID))
						assert.Equal(t, tc.live, cloud.tags(liveBucketID), "the other owner's marker stays")
						return
					}
					require.NoError(t, err)
					assert.Contains(t, opsFor(events, "logs"), deploy.OpUpdate)
					if !dryRun {
						want := stackTags(t, "test", bucketType, "logs")
						want["team"] = "b"
						assert.Equal(t, want, cloud.tags(liveBucketID))
					}
				})
			}
		}
	}
}

// Red first: without the vet, the update writes this stack's markers over the other stack's.
func TestWithoutTheVetAnUpdateOverwritesAnotherStacksMarker(t *testing.T) {
	t.Parallel()

	cloud := newLiveCloud()
	regs := bucketRegs("a")
	store := createdLive(t, cloud, &regs)
	cloud.retag(liveBucketID, stackTags(t, "other", bucketType, "logs"))
	_, err := run(t, store, liveHost(cloud, &regs), runConfig{markers: true, persist: true, refresh: true})
	require.NoError(t, err)
	assert.Equal(t, stackTags(t, "test", bucketType, "logs"), cloud.tags(liveBucketID))
}

// An object an adopted (never marked) stack holds is updated and marked, and an import is still marked in place by
// the update after it, with no read beyond the import's own two.
func TestUpdateMarksAdoptedAndImportedObjects(t *testing.T) {
	t.Parallel()

	cloud := newLiveCloud()
	regs := bucketRegs("a")
	store := newCountingStore(t)
	_, err := run(t, store, liveHost(cloud, &regs), runConfig{persist: true})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"team": "a"}, cloud.tags(liveBucketID))
	_, err = run(t, store, liveHost(cloud, &regs), runConfig{markers: true, vet: true, persist: true, refresh: true})
	require.NoError(t, err)
	assert.Equal(t, stackTags(t, "test", bucketType, "logs"), cloud.tags(liveBucketID))

	cloud = newLiveCloud()
	cloud.put("live-1", map[string]any{"bucket": "logs", "tags": map[string]any{"team": "a"}})
	regs[0].importID = "live-1"
	_, err = run(t, newCountingStore(t), liveHost(cloud, &regs), runConfig{markers: true, vet: true, persist: true})
	require.NoError(t, err)
	assert.Equal(t, stackTags(t, "test", bucketType, "logs"), cloud.tags("live-1"))
	assert.Equal(t, 2, cloud.readCount(), "the import vet's read and the import step's")
}

// A record-owned type has no marker to check: it is updated on its record's word and nothing is read for it.
func TestUpdateOfARecordOwnedTypeFollowsTheRecord(t *testing.T) {
	t.Parallel()

	cloud := newLiveCloud()
	policy := func(doc string) []liveRes {
		return []liveRes{{typ: policyType, name: "pol", inputs: map[string]any{"bucket": "logs", "policy": doc}}}
	}
	regs := policy("{}")
	store := createdLive(t, cloud, &regs)
	regs = policy(`{"a":1}`)
	_, err := run(t, store, liveHost(cloud, &regs), runConfig{markers: true, vet: true, persist: true})
	require.NoError(t, err)
	assert.Equal(t, 1, cloud.updateCount("pol-1"))
	assert.Zero(t, cloud.readCount())
}

// A rename through an alias finds the old URN's marker on the live object, and the update rewrites it in place.
func TestUpdateOfARenamedResourceRewritesItsMarker(t *testing.T) {
	t.Parallel()

	for _, program := range []bool{false, true} {
		cloud := newLiveCloud()
		regs := bucketRegs("a")
		store := createdLive(t, cloud, &regs)

		renamed := deploytest.NewLanguageRuntimeF(func(_ plugin.RunInfo, monitor *deploytest.ResourceMonitor) error {
			_, err := monitor.RegisterResource(bucketType, "archive", true, deploytest.ResourceOptions{
				Inputs:    resource.NewPropertyMapFromMap(regs[0].inputs),
				AliasURNs: []resource.URN{bucketURN()},
			})
			return err
		})
		_, err := run(t, store, deploytest.NewPluginHostF(nil, nil, renamed, nil, nil, cloud.loaders()...),
			runConfig{markers: true, vet: true, persist: true, refresh: true, program: program})
		require.NoError(t, err, "program=%v", program)
		assert.Equal(t, stackTags(t, "test", bucketType, "archive"), cloud.tags(liveBucketID), "program=%v", program)
		assert.True(t, hasRecord(t, store, resource.NewURN("test", "test", "", bucketType, "archive")))
		assert.False(t, hasRecord(t, store, bucketURN()), "the record moved with the rename")
	}
}

// --- The update vet on its own, over a fake provider.

func vetUpdate(v *updateVetter, prov plugin.Provider, urn, was resource.URN, aliases ...resource.URN) error {
	return v.VetUpdate(context.Background(), deploy.UpdateVetRequest{
		Old:     &pkgresource.State{URN: was, Type: was.Type(), ID: liveBucketID},
		New:     &pkgresource.State{URN: urn, Type: urn.Type()},
		Aliases: aliases, Provider: prov,
	})
}

func TestUpdateVetReads(t *testing.T) {
	t.Parallel()

	cloud := newLiveCloud()
	cloud.put(liveBucketID, map[string]any{"bucket": "logs"})
	v := newUpdateVetter(newCatalog(), nil)

	// A gone object is the provider's to report.
	missing := newLiveCloud()
	require.NoError(t, vetUpdate(v, missing.provider(), bucketURN(), bucketURN()))
	assert.Equal(t, 1, missing.readCount())

	// An alias of this stack accounts for a marker the record's own URN does not; another stack's never does.
	elsewhere := resource.NewURN("test", "test", "", bucketType, "elsewhere")
	cloud.retag(liveBucketID, stackTags(t, "test", bucketType, "elsewhere"))
	require.Error(t, vetUpdate(v, cloud.provider(), bucketURN(), bucketURN()))
	require.NoError(t, vetUpdate(v, cloud.provider(), bucketURN(), bucketURN(), elsewhere))
	cloud.retag(liveBucketID, stackTags(t, "other", bucketType, "logs"))
	var refused *UpdateRefusedError
	require.ErrorAs(t, vetUpdate(v, cloud.provider(), bucketURN(), bucketURN(),
		resource.NewURN("other", "test", "", bucketType, "logs")), &refused)
	assert.Equal(t, "test/other", refused.Marker)

	// A failed read refuses; an unhealthy object's read still carries its tags, which decide.
	readWith := func(tags map[string]string, readErr error) plugin.Provider {
		p := cloud.provider()
		p.ReadF = func(context.Context, plugin.ReadRequest) (plugin.ReadResponse, error) {
			var out *property.Map
			if tags != nil {
				m := resource.FromResourcePropertyMap(resource.PropertyMap{
					"tags": resource.NewProperty(resource.NewPropertyMapFromMap(toAny(tags))),
				})
				out = &m
			}
			return plugin.ReadResponse{
				ID: liveBucketID, Outputs: out, Status: resource.StatusPartialFailure,
			}, readErr
		}
		return p
	}
	err := vetUpdate(v, readWith(nil, errors.New("throttled")), bucketURN(), bucketURN())
	require.ErrorContains(t, err, "throttled")
	unhealthy := &plugin.InitError{Reasons: []string{"not ready"}}
	require.NoError(t, vetUpdate(v, readWith(stackTags(t, "test", bucketType, "logs"), unhealthy),
		bucketURN(), bucketURN()))
	require.ErrorAs(t, vetUpdate(v, readWith(stackTags(t, "other", bucketType, "logs"), unhealthy),
		bucketURN(), bucketURN()), &refused)

	// A record that says "marker" for a type plunge cannot find markers on refuses, as the delete vet does.
	v.owners[policyURN()] = &ownershipEntry{By: OwnershipMarker}
	require.ErrorContains(t, vetUpdate(v, cloud.provider(), policyURN(), policyURN()), "cannot tell where")
	require.NoError(t, vetUpdate(newUpdateVetter(newCatalog(), nil), cloud.provider(), policyURN(), policyURN()))
}

// With --run-program the refresh only reaches what the program registers, so a resource taken out of the program
// is read by the delete vet itself, and a live marker naming another stack refuses its delete (INTENTIUS/plunge#86).
func TestRunProgramDeleteReadsTheLiveMarker(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		live   func(t *testing.T) map[string]string
		refuse bool
	}{
		{"own marker", func(t *testing.T) map[string]string { return stackTags(t, "test", bucketType, "logs") }, false},
		{"another stack", otherStacksTags, true},
	} {
		for _, dryRun := range []bool{true, false} {
			cloud := newLiveCloud()
			regs := bucketRegs("a")
			store := createdLive(t, cloud, &regs)
			cloud.retag(liveBucketID, tc.live(t))

			regs = nil
			events, err := run(t, store, liveHost(cloud, &regs), runConfig{
				markers: true, vet: true, persist: true, refresh: true, program: true, dryRun: dryRun,
			})
			assert.Equal(t, 1, cloud.readCount(), "%s, dryRun=%v", tc.name, dryRun)
			if tc.refuse {
				require.Error(t, err, "%s, dryRun=%v", tc.name, dryRun)
				assert.Contains(t, errorText(events), `"test/other"`)
				assert.False(t, cloud.wasDeleted(liveBucketID))
				continue
			}
			require.NoError(t, err, "%s, dryRun=%v", tc.name, dryRun)
			assert.Equal(t, !dryRun, cloud.wasDeleted(liveBucketID))
		}
	}
}
