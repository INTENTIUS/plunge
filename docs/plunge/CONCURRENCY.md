# Two runs at once on the plunge backend

What happens when two runs write one stack's state at the same time on the
plunge record backend (`plunge+file://`, `plunge+s3://`, `plunge+azblob://`,
`plunge+gs://`, `plunge+k8s://`). The backend is `pkg/backend/plunge`; the record store under it
is choudoufu's public `staterecord` package (`github.com/intentius/choudoufu/pkg/staterecord`), a module
dependency of `pkg/go.mod` since INTENTIUS/plunge#39.

## No stack lock

An update, preview, refresh, import or destroy on the plunge backend takes no
stack lock. Each piece of state is its own record, and every record write is
one conditional request, decided by the store in one atomic step:

| Write | Condition |
|---|---|
| Create a record | `If-None-Match: *` (S3, Azure Blob), a does-not-exist precondition (GCS), a create that fails on an existing Secret (Kubernetes), a hard link that fails on an existing name (local) |
| Update a record | the version this run read: `If-Match` (S3, Azure Blob), `ifGenerationMatch` (GCS), the Secret's `resourceVersion` (Kubernetes), a compare under a one-write lock file (local) |
| Delete a record | the same condition on the delete |

The local store is for one host: its conditional writes hold a lock file for
the length of one file write, not across a run.

## What a record is

| Key under `stacks/<project>/<stack>/` | Holds |
|---|---|
| `resources/<urn>` | every state for one URN (the live one and any pending delete), and the pending operations on it |
| `outputs/<name>` | one root Stack output |
| `secrets` | the secrets configuration, created once and never rewritten |
| `snippets/<uuid>`, `extensions/<ref>` | one PCL snippet, one extension blob |

A run writes only the records whose content changed since it read them. A
secret re-encrypted to a new ciphertext is compared by its plaintext, so it is
not a change. Two runs changing different resources of one stack both land:
neither writes the other's records.

`plunge+k8s://<namespace>[/<prefix>]` keeps each record in a Secret in that
namespace, labelled with the estate (the `estate` query key, else the
namespace) that choudoufu's estate-boundary admission policy fences writes
with. The cluster is reached through the kubeconfig (`kubeconfig` and
`context` query keys, else `KUBECONFIG`) or `in_cluster=true`. The DIY backend
has no Kubernetes store, so the stack metadata lives at the DIY URL the
`metadata` query key names, for example
`plunge+k8s://records?metadata=s3://bucket/meta`; a URL without one is refused
by name (`MissingMetadataURLError`).

`plunge+azblob://` reads the storage account's settings when it opens the
store: blob versioning on, a lifecycle rule that deletes previous versions, and
no anonymous blob access. It needs the `resource_group` and `subscription_id`
query keys (or `AZURE_RESOURCE_GROUP` and `AZURE_SUBSCRIPTION_ID`) to read
them. A setting that fails, or that could not be read, refuses the open by
name (`ContractRefusedError`, with the fix for each). Naming the setting in
the `allow_insecure` query key or `PLUNGE_ALLOW_INSECURE` proceeds past it; a
lifecycle rule that deletes current records cannot be waived.

Without an `endpoint` or `metadata_host` query key, `plunge+azblob://` is real
Azure (`https://<account>.blob.core.windows.net`, azidentity's default
credential chain). With either, it talks only to the endpoints the URL names
and never falls back to the shell's Azure login (INTENTIUS/plunge#35):

- `endpoint` is the account's blob service URL, for floci-az
  `https://<account>.blob.localhost:<port>` under
  `FLOCI_AZ_STORAGE_SUFFIX=localhost:<port>`; the container is appended.
- `metadata_host` (`localhost:4577`) serves `/metadata/endpoints`, as the azure
  provider's `metadataHost` does. It gives the storage suffix when `endpoint`
  is unset, and ARM and the login endpoint for the settings check.
- The blobs are signed with `ARM_ACCESS_KEY` (or `AZURE_STORAGE_KEY`), else
  `ARM_SAS_TOKEN` (or `AZURE_STORAGE_SAS_TOKEN`), else a client secret
  (`ARM_TENANT_ID`, `ARM_CLIENT_ID`, `ARM_CLIENT_SECRET`) against the metadata
  host's login endpoint. Secrets come from the environment only, since the
  backend URL is saved and printed. With none of them the open is refused.
- The settings check reads ARM, so it needs `metadata_host` and the client
  secret, plus `resource_group` and `subscription_id`. Without them each
  setting is reported unreadable with the reason, and the open is refused
  unless `allow_insecure` names them.

- The stack metadata half is the DIY backend's go-cloud bucket
  (`gocloud.dev/blob/azureblob`), which builds its own client and refuses query
  keys it does not know. The backend rewrites the metadata URL before opening
  it (`pkg/backend/plunge/azblobmeta.go`): plunge's own keys are dropped, and
  the endpoint is spelled in go-cloud's `domain`, `protocol`, `cdn` and
  `localemu` keys so that go-cloud's service URL is exactly the record store's
  endpoint. go-cloud signs with `AZURE_STORAGE_ACCOUNT` plus
  `AZURE_STORAGE_KEY`, or `AZURE_STORAGE_SAS_TOKEN`; it does not read
  `ARM_ACCESS_KEY` or `ARM_SAS_TOKEN`. With neither it would use
  `AZURE_STORAGE_CONNECTION_STRING`, whose own endpoint replaces the URL's, or
  build `DefaultAzureCredential`, so the open is refused by name in both cases.
  It is also refused when the endpoint (or the blob URL a `metadata_host`'s
  storage suffix gives) is not local (`localhost`, `*.localhost` or a loopback
  address), when `AZURE_STORAGE_ACCOUNT` names another account than the URL,
  and for an endpoint go-cloud cannot spell: on `127.0.0.1` or `localhost` it
  puts the account in the path, so Azurite's form is
  `http://127.0.0.1:10000/<account>`.
- Without `endpoint` or `metadata_host`, go-cloud's own `domain`, `protocol`,
  `cdn` and `localemu` keys, and `AZURE_STORAGE_DOMAIN`,
  `AZURE_STORAGE_PROTOCOL`, `AZURE_STORAGE_IS_CDN` and
  `AZURE_STORAGE_IS_LOCAL_EMULATOR`, are refused: they would move the stack
  metadata while the records stayed on real Azure.

For example, against floci-az:
`plunge+azblob://records?storage_account=devacct&resource_group=rg&subscription_id=<sub>&metadata_host=localhost:4577&endpoint=https://devacct.blob.localhost:4577`
with `ARM_TENANT_ID`, `ARM_CLIENT_ID` and `ARM_CLIENT_SECRET` set to floci-az's
fakes, and `AZURE_STORAGE_ACCOUNT=devacct` with `AZURE_STORAGE_KEY` set to the
account's key for the stack metadata.

`plunge+s3://` and `plunge+gs://` check their bucket the same way when they
open it. S3: `versioning`, `lifecycle` (a rule that expires noncurrent
versions under the records' prefix) and `public_access_block`; the
`bucket_owner` query key, when set, makes every request carry S3's
`ExpectedBucketOwner`. GCS: `object_versioning`, `noncurrent_lifecycle`,
`public_access_prevention` and `uniform_bucket_level_access`, plus
`list_isolation`, which warns and never refuses. The names are the ones
`allow_insecure` takes.

Against an emulator, `plunge+s3://` and `plunge+gs://` follow plunge#35's
rule and never build the SDK's default credential chain, which can reach the
EC2 instance metadata service (169.254.169.254), SSO, STS, the GCE metadata
server (metadata.google.internal) or oauth2.googleapis.com
(INTENTIUS/plunge#50, `pkg/backend/plunge/localstores.go`):

- `plunge+s3://` with an `endpoint` query key, or with `AWS_ENDPOINT_URL_S3` or
  `AWS_ENDPOINT_URL` set, builds its client by hand with `AWS_ACCESS_KEY_ID`,
  `AWS_SECRET_ACCESS_KEY` and an optional `AWS_SESSION_TOKEN`. A missing key,
  or a `profile` query key (a profile outranks the environment's keys in the
  SDK and can resolve through SSO or an assumed role), refuses the open.
- `plunge+gs://` with `STORAGE_EMULATOR_HOST` set sends
  `GOOGLE_OAUTH_ACCESS_TOKEN` as a static bearer token, else no credential.
  The client is built with no credential lookup.
- The stack metadata half is the DIY backend's go-cloud bucket, which builds
  its own clients. The backend checks the metadata URL (the URL inside
  `plunge+`, or `plunge+k8s://`'s `metadata` key) before opening it: an s3 URL
  with a custom endpoint needs the two AWS keys (go-cloud's chain then takes
  them and resolves nothing else), and a gs URL under `STORAGE_EMULATOR_HOST`
  needs `GOOGLE_OAUTH_ACCESS_TOKEN` or `GOOGLE_CREDENTIALS`, which the DIY
  backend reads before falling back to application default credentials.
  go-cloud follows only `STORAGE_EMULATOR_HOST` and refuses query keys it does
  not know, so a `plunge+gs://` `endpoint` key is refused by name.

URLs naming none of these use the SDKs' default chains, as before.

## Races

| Race | Outcome |
|---|---|
| Two runs change different resources | Both land. The snapshot assembled from the records passes `VerifyIntegrity` |
| Two runs change the same resource's record | The first write wins. The second is told by name (`RecordConflictError`, naming the URN and both versions) and writes nothing over it |
| An update racing a destroy of one resource | The loser's conditional write finds a different version, or no record, and is told by name |
| Two first runs create the default provider | The provider's ID is derived from its URN and configuration, so both write the same record; the second adopts the first's |
| A run of an older program version, after a newer one created a resource | The older run keeps the resource, with a warning naming it and both program stamps |
| A run changes a resource that depends on, is a child of, or is deleted with one another run has an operation in flight on | The run is refused before the provider is called (`InFlightDependencyError`, naming both resources, the link and the record). Nothing is written for the dependent, so it holds no value from the other run's unfinished state. Provider links need no check: a provider's record keeps no pending operations |

Every record carries the program stamp (commit and commit time, from git or
from `PLUNGE_PROGRAM_COMMIT` and `PLUNGE_PROGRAM_TIME`) of the run that last
wrote it. A run deletes a resource it no longer declares only when that stamp
is not newer than its own.

## C1: two creates of one client-named resource

Two runs creating the same resource of a covered type ask the cloud for the
same name. The cloud's uniqueness constraint refuses the second create, and
the loser's next run binds the winner's object by its ownership markers
(`plunge-stack`, `plunge-urn`) and creates nothing. When the winner's record
has landed, the next run plans against that record instead.

plunge gets there by naming the resource itself. In place of upstream's random
suffix, the provider's Check is proposed `<name>-<hash>`, where `<name>` is the
URN's name and `<hash>` is seven hex digits of a SHA-256 over the project, the
stack, the URN's qualified type and the name. The same inputs give the same
name on every run and every machine, and two stacks sharing an account get
different names. Where the schema gives a maximum length, the name part is cut
to fit (leaving room for a suffix the provider appends, such as `.fifo`) and
the hash is kept. A replacement of such a resource deletes the old object
before creating the new one, since both would need the same name; the run
warns once per replaced resource when the provider alone would have created
the replacement first.

A type is covered when all of these hold:

| Family | Name evidence |
|---|---|
| pulumi-aws, pulumi-azure, pulumi-gcp (bridged) | the field the bridge's `GetMapping("terraform")` marks autonamed, whose Terraform argument forces a new resource, and which choudoufu's `pkg/identity` builds the type's import identity from (or names as its `UniqueName`) |
| aws-native | metadata.json's `autoNamingSpec` property is in the type's `primaryIdentifier` (206 types at v1.83.1); `maxLength` is read from the same spec |

and the type carries ownership markers (a map or key/value-array tags
property, not classed markerless by `pkg/identity`), and its family's lister
lists it consistently (see the bind phase in `pkg/backend/plunge/bind.go`), so
the loser can find the winner, or the type's import ID is its name alone (see
below). The provider has to support autonaming configuration: one that does not
ignores the proposed name, the engine warns, and the record says C1 does not
cover the resource.

What the program and the user say comes first. A name the program sets is used
as given. A `pulumi:autonaming` config is used as given when it has no random
part. One with a random part (`${hex(n)}`, `${alphanum(n)}`, `${string(n)}`,
`${num(n)}`, `${uuid}`) on a covered type is refused by name
(`RandomAutonamePatternError`); `PLUNGE_ALLOW_RANDOM_AUTONAMES=true` keeps it,
and those resources are then outside C1.

Every resource record says where its name came from and whether C1 covers it,
with the reason when it does not (`ownership.autoname`: `by`, `name`, `c1`,
`uncovered`). Types C1 does not cover keep upstream's autonaming; where their
family lister covers them, a duplicate create is caught by the marker listing
instead.

When no lister covers a covered type, its listing failed, or its eventually
consistent listing found nothing (Cloud Asset Inventory, or a listing whose
consistency is unmeasured), and the type's
import ID is its name alone (one pkg/identity component holding only the
autonamed argument, or an aws-native primary identifier of the name alone), the
loser's re-run reads the object by its name with the provider's Read. The name
is the program's own, or plunge's deterministic name. An object that carries the
resource's markers is bound; one without them is left alone and the create fails
at the cloud as before. The record says what the read found
(`ownership.byName`).

### What C1 leaves open

Each of these keeps upstream's behaviour, and the record's
`ownership.autoname.uncovered` says which applies. `<tf>` is the Terraform type,
`<arg>` the autonamed argument, `<cf>` the CloudFormation type.

| Gap | `uncovered` reason |
|---|---|
| aws-native type whose name is not in its `primaryIdentifier` (`aws-native:sqs:Queue`, whose identifier is `queueUrl`) | `<cf>'s primary identifier (<ids>) does not include its name <prop>` |
| aws-native type with no autonamed property | `<cf> has no autonamed property in the aws-native metadata` |
| Bridged type whose mapping marks no field autonamed | `the provider's mapping marks no property of <tf> as autonamed` |
| Bridged type whose autonamed argument can change in place | `<tf>'s <arg> can change in place, so it is not taken as the type's identity` |
| Bridged type with no pkg/identity row (every azurerm type, and AWS and Google types the table does not list) | `pkg/identity has no row for <tf>, so nothing says its <arg> is unique` |
| Bridged type whose row is server-assigned or built from other arguments, with no `UniqueName` | `pkg/identity's row for <tf> does not build its identity from <arg> or name it unique` |
| Kubernetes (`metadata.name`) and azure-native: no autoname schema is read | `the schema gives no evidence that this type's names are unique` |
| Untaggable type | `the type carries no ownership marker, so the loser of a racing create has nothing to bind by` |
| Type pkg/identity classes markerless | `pkg/identity classes <tf> as markerless, so the loser of a racing create has nothing to bind by` |
| A random `pulumi:autonaming` pattern kept with `PLUNGE_ALLOW_RANDOM_AUTONAMES=true` | `the pulumi:autonaming pattern has a random part (<exprs>), kept because PLUNGE_ALLOW_RANDOM_AUTONAMES=true` |
| A provider without autonaming-configuration support | `the <pkg>@<version> provider does not support autonaming configuration, so it ignores the proposed name <name> and picks its own` |

Three limits apply inside covered types, and no record reason marks them:

- A bridged type's maximum name length is not in `GetMapping` (the bridge does
  not marshal `AutoNameOptions`), so plunge proposes the full name. A name over
  the maximum is refused by the provider's Check, naming the resource, where
  upstream would have cut its random name. Set the name in the program, or a
  shorter `pulumi:autonaming` pattern without a random part.
- The loser of a racing create is not retried inline. Its run fails with the
  cloud's already-exists error and the re-run binds the winner.
- A covered type that no lister covers and whose import ID is more than its
  name (a pulumi-aws multi-part identifier that choudoufu's `pkg/identity` cannot translate,
  see C2 below) has no by-name read: its record carries `ownership.unlisted`,
  and a winner that stopped before its record write is refused by the cloud on
  every re-run until it is imported by hand. The by-name read also skips a name set by a
  `pulumi:autonaming` pattern, since the binder does not evaluate patterns.

## Saved plans

`plunge preview --save-plan` stamps the plan with the version of each record
it was computed against, and `plunge up --plan` checks the stamp before the
update runs. When any of those records has moved since, or the plan carries no
stamp, the update is refused by name (`PlanMovedError`, `UnstampedPlanError`)
and plunge exits 40.

Stock Pulumi uses 3 for an authentication error, and its exit codes grow one
at a time from 0, so plunge's code sits well above them and below the sysexits
range (64 to 78). choudoufu and chant give a moved plan 3, so a driver that
reads plunge's exit status maps 40 to its own moved-plan code. A test in
`pkg/backend/plunge` reads `pkg/cmd/pulumi/cmd/exit_codes.go` and fails if an
upstream merge adds a code equal to 40.

## C2: the listings behind the collision check

Before a create, the bind phase lists the type's live objects carrying the
resource's markers. One object is bound; two or more are refused by name
(`CollisionError`, naming every ID). The refusal proves there is no duplicate
only when the listing sees a create the moment it returns. Each family lists
through the service's own store. Among the clouds, the collision claim is made
only for AWS Cloud Control and Cloud Storage; every other Google Cloud service
and ARM bind, consistency unmeasured. A Kubernetes LIST is the API server's
quorum read, and keeps its claim.

| Family | Listing | C2 |
|---|---|---|
| pulumi-aws, aws-native | Cloud Control `ListResources` on the CloudFormation type. A pulumi-aws type with a multi-part identifier is covered when choudoufu's `pkg/identity` row spells its Terraform id from exactly those parts, and the identifier is translated to it (choudoufu `pkg/identity/cloudcontrol.go`, choudoufu#2286), or when its translation is written out from the Terraform importer (`cloudcontrol_hand.go`: EIP, ECS service, three GuardDuty detector children, QuickSight folder, three SageMaker domain children). `aws_budgets_budget_action` stays unlisted: its id starts with the account ID, which Cloud Control does not carry | claimed |
| pulumi-azure, azure-native | ARM's own list, filtered by the `plunge-urn` tag | binds, consistency unmeasured (the measurement on a real subscription is the maintainer's) |
| pulumi-kubernetes | a LIST of the kind by label selector, answered from a quorum read | claimed |
| pulumi-gcp, Cloud Storage | the bucket list, which Google documents as strongly consistent | claimed |
| pulumi-gcp, every other service | the type's own service list (`pkg/backend/plunge/gcplist`): the parent collection of the Asset name choudoufu's `pkg/identity` gives the type, `projects/<project>/topics` for a topic. 143 types across 28 services at choudoufu's pkg/identity pin, plus ten server-assigned types written out from choudoufu's gcpsweep (Vertex AI, Document AI, Transcoder, Service Directory, reCAPTCHA Enterprise, Managed Microsoft AD): 153 in all, plus three written out with no Asset name (`gcplist/handwritten.go`: Cloud SQL instances, GKE clusters listed at `locations/-`, Assured Workloads workloads under their organization), 156 in all, listed by `gcplist.Covered()` and the same set choudoufu lists (`gcplist/testdata/covered-types.txt`) | binds, consistency unmeasured |

A pulumi-gcp type outside `gcplist.Covered()`, or one whose list path cannot be
filled from the resource's inputs and the provider's project, region and zone,
is searched through Cloud Asset Inventory. That index lags its services, so it
binds and does not back the collision check either.

### Where the listings call

Each lister calls where the provider does, from the same provider
configuration (INTENTIUS/plunge#27). The Cloud Control lister takes its
endpoint from `PLUNGE_CLOUDCONTROL_ENDPOINT` when it is set, else from the
provider's `endpoints` (`aws:endpoints` on a default provider): its
`cloudcontrol` entry, then `AWS_ENDPOINT_URL_CLOUDCONTROL` or
`AWS_ENDPOINT_URL`, then the one URL every entry shares (a stack pointing
every service at floci). A Google Cloud list uses the service's
`<service>CustomEndpoint` input or its `GOOGLE_*_CUSTOM_ENDPOINT` variable, and
Asset Inventory uses `cloudAssetCustomEndpoint`. An ARM list for an azure
provider with a `metadataHost` (or `ARM_METADATA_HOSTNAME`) goes to the ARM
endpoint that host's `/metadata/endpoints` names, with a token from the login
endpoint and audience it names. The token comes from a client secret in the
environment only (`ARM_TENANT_ID`, `ARM_CLIENT_ID`, `ARM_CLIENT_SECRET`),
never azidentity's default chain; without the three the listing is skipped.
When the metadata host is local, an ARM or login endpoint it names that is not
local skips the listing too.

When the configuration names custom endpoints and none that the listing can
use (an `aws:endpoints` with several URLs and no `cloudcontrol` entry, a google
provider with custom endpoints for other services, an azure provider with
custom endpoints other than a `metadataHost`), the listing is
skipped. plunge warns once, naming the stack and the service, records the
reason in `ownership.unlisted`, and runs no bind or collision check for those
creates. It never falls back to the cloud's public endpoint. The sweep for
unrecorded marked objects skips the same listings with the same warning.

Where the claim is not made, two marked objects are still refused by name, and
one is still bound; what is not claimed is that an empty listing proves no
other run's create landed a moment before.

Each resource record says which listing ran when it was created
(`ownership.listing`, for example `gcp: pubsub.googleapis.com list of
projects/plc/topics (binds, consistency unmeasured)`), and `ownership.unlisted`
holds the reason when the collision check does not cover it, starting `binds,
consistency unmeasured` for ARM and for a Google Cloud service other than
Cloud Storage.

### Unrecorded marked objects

When two runs race to create one resource and both creates land, the second
record write is refused (`RecordConflictError`) and the next run plans from
the winner's record. Bind runs only for creates, so the loser's object would
never be looked at again. After each `up` and `preview`, once the run's records
are written, plunge lists every type the run marked through the listings above,
asking only for the `plunge-stack` marker, and warns about each live object
that carries it and that no record of the stack names:

```
plunge: unrecorded marked object: the aws:s3/bucket:Bucket logs-2 carries this stack's ownership marker, ...
```

The warning names the type, the ID and, when the markers can be read back, the
URN they name. plunge never deletes the object: delete it if it is a
duplicate, or import it. Every listing of a service's own store is swept,
whether or not C2 is claimed for it. Cloud Asset Inventory is not, since a
lagging index can still list an object that was just deleted. A type with no lister is not swept. An object another
run created a moment ago and has not recorded yet is reported too, so check
with a second run before deleting anything.

## Deletes: the marker decides

plunge implements per-resource records that hold the full state, with
ownership markers binding creates and, since INTENTIUS/plunge#37, vetting
deletes. A record is never read as permission to delete, the same rule as
choudoufu's `internal/live/doc.go`. Before any delete step exists, every
object the run would delete is checked against its live marker. This
includes `destroy`, which the program-stamp guard above exempts.

| The live object | Outcome |
|---|---|
| Carries this stack's `plunge-stack` and `plunge-urn` markers | Deleted |
| Has a marker naming another stack, or another resource of this stack | The run is refused |
| Is of a type that takes markers, but carries none | The run is refused. Tags stripped by hand are not consent to delete |
| Is of a type that carries no marker | Deleted on the record's word; the record's `ownership` entry says `"by": "record"` and why |
| Is gone | Nothing to delete, as before |

The refusal (`DeleteRefusedError`) names each URN, its object ID, what its
marker says (another stack's name, or nothing), its record key and the
command that removes the record (`plunge state delete '<urn>'`). No delete
runs. Ruled 2026-10-26: refuse, like choudoufu, for both cases.

Record-owned types are the ones whose ownership only the record can carry:
a type with no tags (labels) argument, a tags property of a shape plunge does
not write, a type whose schema could not be read, and a type `pkg/identity`
classes markerless (choudoufu's record-backed types). The injector writes
the `ownership` entry for each when the resource is created or updated. A
record with no entry (written before entries, or with `PLUNGE_MARKERS=false`)
is classed from the provider's schema at delete time.

Where the marker comes from: for an object this run refreshed (the default for
update and preview), the refreshed outputs hold the tags or labels, so the
check makes no provider call. Any other marked object is read once through its
provider's Read, the call a refresh makes under the stack's provider
configuration, so it goes only to the endpoints the stack names
(INTENTIUS/plunge#27). That covers `PLUNGE_REFRESH=false`, a `destroy` without
`--refresh`, and a resource taken out of the program under `--run-program`,
whose refresh reads only what the program registers (INTENTIUS/plunge#86).

When it refuses: in `destroy`, before any step but the refresh. In `up`,
deletes are generated after the program's registrations, so the refusal
comes after its creates and updates and before any delete. `plunge up`
previews first and the preview runs the same check, so without
`--skip-preview` the run is refused at the preview. `PLUNGE_MARKERS=false`
turns markers off, the check included.

A replacement's delete is checked the same way (INTENTIUS/plunge#51). When
the engine decides to replace a resource, before the replacement's first
step, the original object is checked, and so is every dependent a
delete-before-replace deletes first. A pending delete that an earlier run's
replacement left in the state is checked with the run's other deletes. The
original shares its URN with the new object, so an original that carries this
stack's markers is deleted as before. One whose marker names another stack, or
that carries none, refuses the run, and nothing is created or deleted. If the
object is this stack's, run an `up` that changes only its tags so the markers
land in place, then make the change that replaces it.

## Imports: the same rules as a marker write

A resource the program registers with `import:` is not in the stack's state
yet, so before INTENTIUS/plunge#51 the injector's create-only-tags refusal
never saw it, and its markers were merged over whatever the live object's
tags held. Now every import is checked before its step exists:

| The type, and the live object | Outcome |
|---|---|
| A type whose tags can only be set at create | The run is refused by URN and type, before any provider call. Marking it would replace it |
| Carries a marker naming another stack, or another resource of this stack | The run is refused; nothing is imported and the marker stays |
| Carries no marker | Imported; the update that follows adds this stack's markers in place |
| Already carries this resource's markers | Imported as is |
| A type that carries no marker | Imported on the program's word, record-owned |

The live object is read once, through its provider's Read under the stack's
provider configuration, the same call the import step makes next. A create
that the bind phase turned into an import was found by its own markers, so it
is not read again. An object of a create-only type that already carries this
resource's markers can still join the stack: drop `import:` and the bind
phase finds it by its markers, where plunge can list the type.

## Updates: never over another owner's marker

An update writes the injected markers over whatever the live object's tags
hold. Before the update step exists, in `up` and `preview`, the live marker is
read the way a delete's is (INTENTIUS/plunge#86):

| The live object | Outcome |
|---|---|
| Carries this resource's markers | Updated |
| Carries a marker naming another stack, or another resource of this stack | The run is refused (`UpdateRefusedError`); the object and its marker stay as they were |
| Carries no marker, or this stack's `plunge-stack` with no `plunge-urn` | Updated, and the update writes this resource's markers |
| Carries the markers of a URN this resource had before | Updated, and the markers are rewritten. The earlier URN is the record's or one the program lists in `aliases` |
| Is of a type that carries no marker | Updated on the record's word |

An unmarked object is updated because the update is what marks it: an adopted
stack gets its markers this way, and so does an object whose tags were
stripped. In `up --skip-preview` the refusal comes when the resource is
reached, so updates made earlier in the run stay. `PLUNGE_MARKERS=false` turns
this check off too. `plunge refresh` and the `plunge import` command do not
check markers.

## Pending operations

A run marks each operation it begins on a custom resource as a pending
operation in that resource's record, and removes it when the operation ends.
A run that crashes leaves its pending operations where they are. They stay on
the URN until a run acts on that resource: another run that does not touch it
carries the record forward unchanged, since it cannot tell a crashed run's
marker from one still in flight. Until it is cleared, a run that would change
a resource depending on it is refused (`InFlightDependencyError`).

To clear one:

- a pending create: `plunge refresh --clear-pending-creates`, or
  `--import-pending-creates <urn> <id>` when the object was created;
- any pending operation: `plunge stack export --file state.json`, remove the
  entry from `pending_operations`, and `plunge stack import --file state.json`.
  An import is the stack's whole state as given, pending operations included,
  so run it only when no other run is in flight on the stack.

## Stack history and backups

The plunge backend keeps no stack history and no checkpoint backups. A run
writes the records whose content changed, and two runs may be writing one
stack's records at once, so there is no single update for a history entry to
describe. `plunge stack history`, `plunge stack export --version` and
`plunge stack rm --remove-backups` on a plunge stack are refused by name
(`UnsupportedOnRecordsError`). `plunge stack export` gives the current state; a
record store with object versioning keeps each record's earlier versions.
`plunge stack ls` counts each stack's resources from its records.

## Reading a stack

The snapshot is assembled from the records on every read, in an order where
each resource comes after its parent, its provider and everything it depends
on. A resource that refers to a parent, a dependency or a provider no record
holds is refused by name (`MissingReferenceError`, naming the resource, the
reference and the record key).

An update and a preview refresh first, so the plan diffs against what the
cloud holds now. `PLUNGE_REFRESH=false` turns that off.

## Design choices

The maintainer reviewed these five on INTENTIUS/plunge#12 (2026-10-25) and
kept each as built.

| Choice | What plunge does | Cost accepted |
|---|---|---|
| Replacing a deterministically autonamed resource | Deletes the old object before creating the new one, warning once per URN when the provider alone would have created first | A window in which neither object exists |
| A new provider resource's ID | A v5 UUID of the URN and the provider's configuration, with secret values hashed as a fixed placeholder, so two first runs converge on one default provider | A forced replace of a provider with identical configuration gets the old ID again |
| Which run may delete a resource the program no longer registers | The run whose program commit time is not older than the stamp on the resource's record (`PLUNGE_PROGRAM_TIME`, else `git log -1 --format=%ct`) | Committer clock skew can misorder two commits, and equal times allow the delete |
| Refresh before update and preview | On by default on the plunge backend; `PLUNGE_REFRESH=false` turns it off | One provider Read per resource on every run |
| Where a saved plan carries its record versions | `plungeRecordVersions` on `apitype.DeploymentPlanV1`, omitted for every other backend | An SDK struct an upstream merge can conflict on |

## CI

Jobs that change different resources of one stack run together. Two jobs that
touch the same record are refused by name. A run that changes a resource
depending on one another run has in flight is refused before the provider is
called (`InFlightDependencyError`). Serialise such jobs, or run the refused one
again. Two stacks need no coordination.
