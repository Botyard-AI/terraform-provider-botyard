# Bot policy upgrade acceptance

The loopback CLI tests (`TestToolPolicyDocumentEdits`, `TestPolicyFullImport`
and the `UpgradeFromV*` cases) do **not** certify a release. Use only a
separately approved, isolated API and disposable organization. The API writer
switch defines the rule identity contract first. Regenerate the provider client
and align its new-rule adapter with that contract before releasing. Never point a
v1 writer at the new API. Record redacted counts and outcomes, not HTTP bodies,
credentials, plans, configuration values or state.

1. On an API **before the typed collection cutover**, use the published v1
   providers to create state **and** rows. Cover built-ins before and after ask
   support, MCP with v1.3.0, omitted, empty and populated asks, and two servers
   exposing the same tool. Ensure actual legacy storage, not merely a legacy
   request. Record row counts, revisions and sibling invariants. Securely
   snapshot both database and state. Restore two independent copies.
2. Upgrade the API on each copy to the same candidate digest. Run once with
   v2-only writes disabled, once enabled. In the enabled environment remove
   all legacy writers first. Use the same signed, published v2 provider in both
   runs; verify the package checksum and version selected by `terraform init
   -upgrade`. Inspect the lockfile diff. No CLI development overrides.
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
   authorized GET. Verify retained IDs in requests for unambiguous edits, new
   IDs only for new rules, no inconsistent-result error even if the server
   renumbers, and a second plan exiting 0. Record whether the candidate accepts
   proposed IDs or replaces them. Check ambiguous simultaneous edits fail
   without a write. Confirm the new-rule ID contract with the API owner.
5. A label plus nested condition must be refused without mutation in the
   disabled lane and round-trip in the enabled lane. With an unmanaged ask,
   introduce a v2-only change outside Terraform. A legacy edit must fail before
   writing. Adopt the equivalent full view **including that ask**, without PUT
   or replacement. Verify the next plan is empty. Check real managed drift still
   plans an update. Save update and destroy plans separately; advance the remote
   revision before applying each. Both must fail, with no overwrite, adoption
   or retry. Verify unreadable, unsupported, stale and forbidden responses retain
   state and do not expose policy data. Check mixed-writer refusal only with
   v2-only content disabled.
6. Record the exact stable Registry version, checksum, provider commit, API
   digest, both flag states, verified lockfile change, and results for each lane
   in the rollout note. Keep release, deployment, writer and flag decisions
   separate. Missing acceptance evidence is not a pass.
