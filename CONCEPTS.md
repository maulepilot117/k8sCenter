# Concepts

Shared domain vocabulary for this project — entities, named processes, and status
concepts with project-specific meaning. Seeded with core domain vocabulary, then accretes
as ce-compound and ce-compound-refresh process learnings; direct edits are fine. Glossary
only, not a spec or catch-all.

## Wizards

### Wizard
A guided, multi-step form that collects operator intent and turns it into a Kubernetes
manifest, rather than asking the operator to write YAML. A Wizard ends at a Review step
where the generated manifest is shown before anything reaches the cluster. Most Wizards
cover a single resource kind; a few cover a namespaced and cluster-scoped pair of kinds,
choosing between them from the scope they were opened at.

A Wizard never assembles the manifest it submits in the browser. It posts the collected
form state to the backend, which owns the translation into YAML, so the manifest an
operator reviews is produced by the same code path that would produce it anywhere else.
Some Wizards additionally show a rough client-built sketch on earlier steps; that sketch
is replaced by the server's manifest on reaching Review and is never what gets applied.
Earlier steps can be revisited, and the manifest is regenerated on arrival at Review, so
it reflects the form state as last submitted rather than a cached earlier one.

### Wizard Preview
The manifest a Wizard generates from its collected form state, rendered server-side and
shown to the operator before apply. It is the Wizard's output and its last checkpoint.

A Preview is editable: the operator may change the YAML by hand before applying, and the
edited text is what gets applied — the form state does not overwrite it afterwards. This
makes the Preview the escape hatch for anything the form cannot express. Generation is a
request that can fail or still be in flight, and the Review step offers no apply action in
either case: a Preview that has not both completed and succeeded cannot be applied.

## Backend Resilience

### Fuzz Oracle
The property a fuzz target asserts about every input it is handed — what makes a generated
input a pass or a failure, as distinct from the generator that produces those inputs.

Rather than inventing an oracle per target, the project reuses a small lettered set and
describes each target by which ones it asserts: **A**, crash-safety, the function never
panics on any input; **B**, parser invariants, parse and format round-trip and output is
always well-formed, including within any declared size bound; **C**, enforcement, no input
slips past a guard; **D**, leak-masking, a secret value never survives into output; **T**,
truncation honesty, any cut of the input is flagged in the output and nothing is reported
cut when nothing was. One target may assert more than one, and some shapes admit only one
— a normalizer is crash-safety only, because it is not invertible.

The oracle determines what a seed corpus must contain. A seed set that passes even against
deliberately broken code proves nothing, so seeds are validated by mutation: remove the
guard the oracle checks and confirm the seeds then fail. Where an oracle checks a constant
that could itself drift, the oracle re-derives that constant independently instead of
reading the production value, so it detects the guard being removed rather than silently
agreeing with it.

## Dashboard

### Widget
A single card on a personal dashboard, declared once in a registry and rendered by a
shared host that owns its sizing, loading and failure states. A Widget declares what it
needs rather than fetching for itself: which cached data sources it reads, which display
modes it implements, and its minimum grid footprint. The host measures the card, picks a
mode from that size, and calls the Widget only once the data it requires is present — so a
Widget's own code never handles loading or failure.

A Widget is registered twice, in the browser and on the server, because the server refuses
a saved layout naming an id it does not know. The two halves are pinned to literals by
tests on both sides, so registering one without the other fails the build rather than
producing an editor that offers something the server will reject.

### Widget Catalog
The set of Widgets an operator can add to a dashboard, grouped into families and searched
from the editor's palette. Catalog membership is not the same as availability: an entry
whose backing feature is not installed on the cluster, or which the account cannot read,
stays in the Catalog but is marked and cannot be added.

### Widget Availability
What a Widget can say when it has no data to show, as four distinct outcomes rather than
one. **Unavailable** means the backing feature is not installed on this cluster, resolved
from that feature's own status route — never inferred from an empty list, because a
CRD-discovered feature returns an empty list whether it is absent or merely quiet.
**Not permitted** means the account cannot read the data and never will from here, so it
carries no retry. **Empty** is the Widget's own content: installed, readable, nothing to
report. **Error** is a failure that may resolve on its own.

Conflating the first with the third is the failure this distinction exists to prevent: a
compliance card on a cluster with no policy engine would otherwise read as full
compliance.

## Shells

### Shell Recording
The replayable record of an interactive pod shell, kept as the terminal output the shell
displayed rather than the keys sent, so a password typed at a hidden prompt is never stored.
Recording is an admin setting that is on by default, and while it is on it fails closed: a
shell whose recording cannot be started or continued is refused or ended rather than run
unrecorded. Only admins list or replay recordings, and each replay is itself audit-logged.

## Backups

### Backup Provider
A system that protects Kubernetes workloads and that k8sCenter reads from and acts
through. Velero (CRDs in the cluster) is one. Rubrik (Rubrik Security Cloud, reached
through its API) is planned as the second. Each provider keeps its own pages, actions and
access rules. Providers share only the Protection Overview, not a common model of
schedules, snapshots or restores.

### Protection Overview
The per-namespace summary in the Backup section that answers "is this namespace
protected, and when was its last good recovery point?" across every Backup Provider. Each
row follows its own provider's access rules, so a user can see one provider's data for a
namespace without seeing another's.

### RSC Connection
An admin-registered link to a Rubrik Security Cloud tenant: a tenant URL plus a
service-account credential. One connection can serve many k8sCenter clusters, each mapped
to the RSC Kubernetes cluster that represents it. Every Rubrik read and write runs as that
service account, so k8sCenter scopes each user by its own Rubrik RBAC grants, not by
Rubrik's permissions.

## Sign-in

### Enrollment Link
A single-use, short-lived link an admin issues for one local account, which lets that
account's owner register a passkey. It is the only way to onboard a new local user, or
recover one who has lost every passkey, once passkeys are available on an install. A newer
link for the same account cancels any unused older one. A recovery command run inside the
backend pod can issue one for a locked-out admin.

### Step-up Window
A short period, opened by re-verifying with your own strongest credential (a passkey,
otherwise your local or LDAP password, otherwise a fresh OIDC sign-in), during which
guarded actions such as revealing a Secret run without another prompt. The UI shows it as
"elevated", and the user can end it early.
