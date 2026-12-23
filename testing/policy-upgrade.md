# Bot policy upgrade acceptance

The loopback CLI tests (`TestToolPolicyDocumentEdits`, `TestPolicyFullImport`
and the `UpgradeFromV*` cases) run against doubles that enforce the API's rule
identity contract. They do **not** certify a release. Neither does an unsigned
local build tested against a real API and database, although that catches
contract mistakes before the release. Certification needs the signed, published
v2 provider.

Use only a separately approved, isolated API and disposable organization. Never
point a v1 writer at the new API. Record redacted counts and outcomes, not HTTP
bodies, credentials, plans, configuration values or state.

The contract under test:

- Botyard assigns every rule ID. A known ID keeps its identity through edits,
  reorders and moves between lists. An unknown ID is a new rule and gets a new
  ID. A missing ID is a removed rule. One write can do all three.
- Duplicate IDs in a document are refused. When the provider cannot tell which
  stored rule is which, it refuses before writing.
- A stale revision gets HTTP 409. Deletes check the revision too.

1. On an API **before the typed collection cutover** (before Botyard 2.0.1026),
   use the published v1 providers to create state **and** rows. Cover built-ins
   before and after ask support, MCP with v1.3.0, omitted, empty and populated
   asks, and two servers exposing the same tool. Ensure actual legacy storage,
   not merely a legacy request. Record row counts, revisions and sibling
   invariants. Securely snapshot both database and state.
2. Stop the old API, migrate the database and start the new API, on Botyard
   2.0.1079 or later. Check that the migration kept every row. Upgrade each
   configuration with `terraform init -upgrade`. For certification, verify the
   package checksum, the selected version and the lockfile diff. Use no CLI
   development overrides.
3. With unchanged rule inputs and no dependencies on deprecated outputs,
   `terraform plan -detailed-exitcode` must exit 0. Check no PUT, DELETE,
   revision change, missing row or sibling change. A later view transition is
   **not** a substitute for this check. On all three built-ins and MCP, test
   create, read, import in a separate workspace without simultaneous management,
   update, external drift, an empty second plan, and guarded destroy. Preserve
   omitted asks on update and clear explicit `[]`. Check permission refusals
   and that inherited policies never count as owned rows.
4. Exercise these ordered rule sequences in the full `document` view on
   **both** resources, keeping siblings unchanged. For `process_start`, use
   `controls = { shells = "block", env_names = [] }` and the following `allow`
   expression. For MCP, omit controls and use a disposable tool declaring all
   five names as optional integer parameters. Keep `block = []` and `ask = []`.

   ```hcl
   # Built-in
   allow = [for n in var.names : {
     when = [{ path = [{ key = "program" }], test = { kind = "program", names = ["/bin/${n}"] } }]
   }]
   # MCP (instead of the preceding allow)
   allow = [for n in var.names : {
     when = [{ path = [{ key = n }], test = { kind = "int" } }]
   }]
   ```

   - Create: `one, two, three`.
   - Reorder: `two, one, three`.
   - Insert in the middle: `two, inserted, one, three`.
   - Delete in the middle: `two, inserted, three`.
   - Reorder and edit: `three, two, edited`.

   After **each** authorized apply, compare the state IDs and order with an
   authorized GET. Verify that every surviving or edited rule keeps its ID, that
   only new rules get new IDs, and that a second plan exits 0. Then replace two
   rules at once, and add a rule in one list while removing one from another.
   Each must succeed in one apply, followed by an empty plan. Finally duplicate
   an existing rule: the apply must fail without a write or a state change.
5. Check that a label plus a nested condition round-trips. With an unmanaged
   ask, introduce content outside Terraform that the original inputs cannot
   express. An edit through those inputs must fail before writing. Adopt the
   equivalent full view **including that ask**, without PUT or replacement.
   Verify the next plan is empty. Check real managed drift still plans an
   update. Save update and destroy plans separately; advance the remote revision
   before applying each. Both must fail, with no overwrite, adoption or retry.
   Verify unreadable, unsupported, stale and forbidden responses retain state
   and do not expose policy data.
6. Record the exact stable Registry version, checksum, provider commit, API
   digest, verified lockfile change and results in the rollout note. Keep
   release and deployment decisions separate. Missing acceptance evidence is
   not a pass.
