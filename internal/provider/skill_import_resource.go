package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

var (
	_ resource.Resource                   = (*SkillImportResource)(nil)
	_ resource.ResourceWithConfigure      = (*SkillImportResource)(nil)
	_ resource.ResourceWithImportState    = (*SkillImportResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*SkillImportResource)(nil)
	_ resource.ResourceWithValidateConfig = (*SkillImportResource)(nil)
)

// skillImportSourceMaxLen mirrors SkillImportRequest.source's maxLength.
const skillImportSourceMaxLen = 500

// SkillImportResource manages a catalogue skill whose content is pulled from a
// source repository (POST /skills/import) and kept on the pinned ref by
// refreshing in place (POST /skills/{slug}/refresh).
//
// The design point is identity: a ref bump is an in-place refresh, never a
// replacement, because a replacement mints a new skill id and silently drops
// every bot assignment that pointed at the old one. `source` therefore has no
// RequiresReplace; every source change is routed through /refresh.
//
// Terraform plan never talks to GitHub. Botyard itself moves a skill along the
// branch or tag it follows, so the commit, files and summary can change between
// two plans. That is not drift: a plan compares where the skill comes from and
// which ref it follows, never the commit.
type SkillImportResource struct {
	data *providerData
}

// SkillImportResourceModel maps the botyard_skill_import resource schema.
//
// `provider` and creator attribution are omitted for the same reasons as on
// botyard_skill (see SkillResourceModel). `updated_at` is omitted because it
// would move on every refresh and show up as noise in every plan.
type SkillImportResourceModel struct {
	Source types.String `tfsdk:"source"`
	Name   types.String `tfsdk:"name"`
	Force  types.Bool   `tfsdk:"force"`

	ID      types.String `tfsdk:"id"`
	Slug    types.String `tfsdk:"slug"`
	Summary types.String `tfsdk:"summary"`
	Scope   types.String `tfsdk:"scope"`
	Files   types.List   `tfsdk:"files"`

	SourceKind types.String `tfsdk:"source_kind"`
	SourceURL  types.String `tfsdk:"source_url"`
	Ref        types.String `tfsdk:"ref"`
	Path       types.String `tfsdk:"path"`
	CommitSHA  types.String `tfsdk:"commit_sha"`
	ImportedAt types.String `tfsdk:"imported_at"`
}

// skillImportFileObjectType is the element type of the read-only `files` list.
func skillImportFileObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"filename": types.StringType,
		"content":  types.StringType,
	}}
}

// skillImportFilesValue converts the API's files into the `files` list value,
// keeping the API's order (sort_order).
func skillImportFilesValue(files []client.SkillFileResponse) (types.List, diag.Diagnostics) {
	var diags diag.Diagnostics
	objType := skillImportFileObjectType()
	elems := make([]attr.Value, 0, len(files))
	for _, f := range files {
		obj, d := types.ObjectValue(objType.AttrTypes, map[string]attr.Value{
			"filename": types.StringValue(f.Filename),
			"content":  types.StringValue(f.Content),
		})
		diags.Append(d...)
		elems = append(elems, obj)
	}
	list, d := types.ListValue(objType, elems)
	diags.Append(d...)
	return list, diags
}

// provenanceAttrs are the Computed attributes whose values are re-derived from
// the server on every create/refresh. ModifyPlan marks them unknown when an
// apply will call the API, and keeps them from state otherwise.
var provenanceAttrs = []string{
	"summary", "source_kind", "source_url", "ref", "path", "commit_sha", "imported_at",
}

// skillImportAcceptedKey stores skillImportAccepted in private state.
const skillImportAcceptedKey = "skill_import_accepted"

// skillImportAccepted is the provenance Terraform last applied. The public
// attributes cannot serve for this: Read overwrites them with what the server
// reports now, so a source changed outside Terraform would look like the one
// Terraform chose.
type skillImportAccepted struct {
	URL    string  `json:"url"`
	Path   string  `json:"path"`
	Ref    *string `json:"ref"`
	Commit string  `json:"commit"`
	// RequestedRef is the `#ref` in configuration at that apply. It differs from
	// Ref when both name the same commit and the server kept the old one.
	RequestedRef *string `json:"requested_ref"`
}

// originIs reports whether record still has the repository and path accepted.
func (a skillImportAccepted) originIs(record skillImportRecord) bool {
	return a.URL == record.url && a.Path == record.path
}

// settled reports whether ref was already applied and the server has not moved
// since, even though it records a different name for the same commit.
func (a skillImportAccepted) settled(ref string, record skillImportRecord) bool {
	return a.RequestedRef != nil && *a.RequestedRef == ref &&
		a.Commit == record.commit && derefString(a.Ref) == derefString(record.ref)
}

func acceptSkillImport(source string, record skillImportRecord) skillImportAccepted {
	return skillImportAccepted{
		URL: record.url, Path: record.path, Ref: record.ref, Commit: record.commit,
		RequestedRef: parseSkillImportSource(source).ref,
	}
}

type privateStateReader interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

type privateStateWriter interface {
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

// loadSkillImportAccepted reads the accepted provenance. State without it falls
// back to the provenance in state, the closest thing to what was last applied.
func loadSkillImportAccepted(ctx context.Context, private privateStateReader, state SkillImportResourceModel) (skillImportAccepted, diag.Diagnostics) {
	fallback := acceptSkillImport(state.Source.ValueString(), skillImportRecordFromState(state))
	fallback.RequestedRef = nil // unknown, so a ref that differs still counts as drift
	raw, diags := private.GetKey(ctx, skillImportAcceptedKey)
	if diags.HasError() || len(raw) == 0 {
		return fallback, diags
	}
	var accepted skillImportAccepted
	if err := json.Unmarshal(raw, &accepted); err != nil {
		diags.AddError("Cannot read private state", "The recorded skill source is not valid JSON: "+err.Error())
	}
	return accepted, diags
}

func saveSkillImportAccepted(ctx context.Context, private privateStateWriter, accepted skillImportAccepted) diag.Diagnostics {
	raw, err := json.Marshal(accepted)
	if err != nil {
		var diags diag.Diagnostics
		diags.AddError("Cannot write private state", err.Error())
		return diags
	}
	return private.SetKey(ctx, skillImportAcceptedKey, raw)
}

// NewSkillImportResource is the resource factory registered with the provider.
func NewSkillImportResource() resource.Resource {
	return &SkillImportResource{}
}

// Metadata sets the resource type name.
func (r *SkillImportResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_skill_import"
}

// Schema defines the botyard_skill_import resource schema.
func (r *SkillImportResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	computedString := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{
			Computed:            true,
			MarkdownDescription: desc,
			PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
		}
	}

	resp.Schema = schema.Schema{
		MarkdownDescription: "Imports a skill into the organization's catalogue from a GitHub repository " +
			"and sets which branch, tag or commit it follows.\n\n" +
			"**Botyard keeps the skill up to date.** It checks a branch, a tag or the default branch for changes " +
			"about every 15 minutes, and bots that use the skill get the new version. `commit_sha`, `summary` and " +
			"`files` then change without Terraform. A plan does not count that as a change to this resource, " +
			"but anything else that uses those attributes will see the new values. To keep the skill exactly as it " +
			"is, pin a commit (`#<commit SHA>`): Botyard never moves it.\n\n" +
			"Changing `source` — typically bumping the pinned ref from `#v1` to `#v2` — **refreshes the " +
			"skill in place**: the skill keeps its `id`, so every bot assignment pointing at it survives. " +
			"`terraform plan` never contacts GitHub; it compares your configuration with the source and ref " +
			"Botyard has recorded.\n\n" +
			"**Editing.** An imported skill's files and summary cannot be edited in Botyard. To change them, edit " +
			"the repository, or make a copy of the skill and edit that.\n\n" +
			"**When `force` is needed.** Pointing the skill at a different repository, path, or skill " +
			"name needs `force = true`; changing only the `#ref` does not. If someone points the skill at " +
			"a different source in Botyard, the next plan shows an update, and putting your `source` back needs " +
			"`force = true` as well. So does attaching a skill that has no source, because that replaces content " +
			"written in Botyard.\n\n" +
			"**Private repositories** need no credential here. The API key the provider uses must belong to " +
			"an actor holding the `skill:private_source.create` permission, and the organization must have a " +
			"GitHub integration connected; the server fetches with that integration. Botyard does not update " +
			"these skills automatically yet. To update one, change its `#ref` or use Update on the skill's page " +
			"in Botyard.\n\n" +
			"To author a skill's files directly in Terraform instead, use `botyard_skill`.",
		Attributes: map[string]schema.Attribute{
			"source": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Where to fetch the skill from (max 500 characters). Accepts a repository " +
					"(`owner/repo`), a directory in one (`owner/repo/path/to/skill`), a named skill in one " +
					"(`owner/repo@skill-name`), a github.com URL, or a skills.sh URL. Pin a branch, tag, or " +
					"commit by appending `#ref` (for example `acme/skills/deploy#v1.2.0`).\n\n" +
					"Changing only the `#ref` of the same coordinate refreshes the skill at the new ref; this " +
					"never needs `force`. Changing the repository, path, or skill name — or removing the `#ref` " +
					"to follow the default branch — re-points the skill at the new source. A re-point needs " +
					"`force = true` for that apply, because the API performs it only under force. Either way " +
					"the skill keeps its `id`.",
			},
			"name": schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Catalogue name for the skill. Defaults to the name declared by the source. " +
					"Set it to resolve a collision with a skill that already exists in the catalogue. The " +
					"name is only applied at import time, so changing it **replaces** the skill (new `id`). When " +
					"the skill has no source, or its source was changed in Botyard, the plan fails unless " +
					"`force = true`, because replacing it deletes that work.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplaceIf(skillImportNameChanged,
						"Changing an explicit name re-imports the skill.",
						"Changing an explicit name re-imports the skill."),
				},
			},
			"force": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "Permit an apply to replace the skill's source. Required to **re-point** the " +
					"skill: to change its repository, path, or skill name, or to drop the `#ref`. Changing " +
					"only the `#ref` on the same source does not need it.\n\n" +
					"It is also required to attach a skill that has no source, such as one authored in Botyard and " +
					"adopted with `terraform import`. Its current content is replaced by the source's.\n\n" +
					"Leaving this `true` means a source set by someone else is replaced without warning, so set it for " +
					"one apply and remove it afterwards. Toggling `force` on its own shows as an in-place update " +
					"that makes no API call.",
			},

			"id": computedString("Unique skill identifier (UUID). Preserved across ref changes; use it " +
				"when assigning the skill to a bot."),
			"slug": computedString("URL-friendly identifier, derived from the name at import and stable " +
				"thereafter. Used as the import ID."),
			"summary": computedString("Catalogue summary, taken from the source."),
			"scope":   computedString("Visibility scope. Imported skills are currently always `org`-scoped."),
			"files": schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "The skill's current files, in order. Read-only: the source " +
					"repository owns them.",
				PlanModifiers: []planmodifier.List{listplanmodifier.UseStateForUnknown()},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"filename": schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "Filename within the skill, e.g. `SKILL.md`.",
						},
						"content": schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "File content.",
						},
					},
				},
			},
			"source_kind": computedString("Where the content was fetched from. Currently always `github` " +
				"(a skills.sh reference resolves to GitHub)."),
			"source_url": computedString("Canonical repository URL, e.g. `https://github.com/owner/repo`."),
			"ref":        computedString("The ref recorded for the source; null means the default branch."),
			"path":       computedString("Directory holding `SKILL.md` within the repository; null means the root."),
			"commit_sha": computedString("Commit the content came from. Moves when Botyard updates the skill " +
				"from a branch or tag. Null when the skill has no source."),
			"imported_at": computedString("When the content was last imported or updated from its source " +
				"(RFC 3339)."),
		},
	}
}

// skillImportNameChanged replaces only when an explicit name differs from
// state. An omitted name is Computed and follows state (UseStateForUnknown).
func skillImportNameChanged(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() || req.StateValue.IsNull() {
		return
	}
	resp.RequiresReplace = !req.ConfigValue.Equal(req.StateValue)
}

// Configure receives the shared provider data.
func (r *SkillImportResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *providerData, got: %T. This is a bug in the provider.", req.ProviderData))
		return
	}
	r.data = data
}

// ValidateConfig catches the source mistakes the API would otherwise reject
// mid-apply. The full grammar is the server's; only the cheap, unambiguous
// rules are mirrored here.
func (r *SkillImportResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var source types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("source"), &source)...)
	if resp.Diagnostics.HasError() || source.IsNull() || source.IsUnknown() {
		return
	}
	resp.Diagnostics.Append(validateSkillImportSource(source.ValueString())...)
}

func validateSkillImportSource(s string) diag.Diagnostics {
	var diags diag.Diagnostics
	trimmed := strings.TrimSpace(s)
	switch {
	case trimmed == "":
		diags.AddAttributeError(path.Root("source"), "Empty source",
			"source must name a skill, e.g. `owner/repo` or `owner/repo/path/to/skill#v1`.")
	case len(s) > skillImportSourceMaxLen:
		diags.AddAttributeError(path.Root("source"), "Source too long",
			fmt.Sprintf("source is %d characters; the API limit is %d.", len(s), skillImportSourceMaxLen))
	case strings.IndexFunc(trimmed, unicode.IsSpace) >= 0:
		diags.AddAttributeError(path.Root("source"), "Source contains whitespace",
			"source must not contain whitespace.")
	}
	return diags
}

// ModifyPlan decides whether an apply will call the API, and makes the plan
// say so.
//
// Attribute-level UseStateForUnknown keeps every Computed value stable, which
// is right for a no-op plan. But a refresh rewrites the provenance, files and
// summary, so whenever an apply will refresh, those are marked unknown here.
//
// A refresh is planned when:
//   - `source` changed in configuration;
//   - the skill has no source (state has no commit_sha) — the apply then fails
//     unless `force` is set;
//   - the skill was pointed at another repository or path outside Terraform,
//     which is refused the same way; or
//   - the `#ref` in configuration no longer matches the ref recorded on the
//     server, i.e. someone refreshed the skill at a different ref out of band.
func (r *SkillImportResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return // destroy, or create (everything is already unknown).
	}
	var plan, state SkillImportResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accepted, diags := loadSkillImportAccepted(ctx, req.Private, state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	recorded := skillImportRecordFromState(state)

	if plan.Name.IsUnknown() {
		resp.Diagnostics.AddAttributeWarning(path.Root("name"), "Skill name is not known yet",
			fmt.Sprintf("If `name` turns out to differ from %q, the skill has to be replaced, which this plan does "+
				"not include. Terraform then stops with \"inconsistent final plan\" and leaves the skill unchanged. "+
				"Plan again once the name is known.",
				state.Name.ValueString()))
	} else if !plan.Name.Equal(state.Name) {
		// A replacement deletes the skill before Update can refuse anything, so
		// this is the only place that can protect that content from it.
		resp.Diagnostics.Append(checkSkillImportReplace(plan, state, recorded, accepted)...)
		return
	}

	if plan.Source.IsUnknown() {
		markSkillImportRefreshUnknown(ctx, resp)
		return
	}
	if !plannedSkillImportRefresh(plan, state, accepted) {
		return
	}
	markSkillImportRefreshUnknown(ctx, resp)
	if plan.Force.IsUnknown() {
		return // Whether the apply is refused depends on a value not known yet.
	}

	// Predict the apply from the provenance recorded in state. The apply
	// decides again from a fresh GET; this only makes a refusal visible early.
	action := decideSkillImportRefresh(plan, state, recorded, accepted, plan.Force.ValueBool())
	switch action.kind {
	case skillRefreshNone, skillRefreshRef, skillRefreshRepoint:
	case skillRefreshBlockedDetached:
		resp.Diagnostics.AddAttributeWarning(path.Root("source"), skillImportNoSourceSummary,
			skillImportNoSourceDetail(state.Slug.ValueString(), plan.Source.ValueString())+
				"\n\nAs planned, this apply will fail.")
	case skillRefreshBlockedRepoint:
		resp.Diagnostics.AddAttributeWarning(path.Root("source"), "Changing the skill's source needs force",
			skillImportRepointDetail(state.Slug.ValueString(), plan.Source.ValueString())+
				"\n\nAs planned, this apply will fail.")
	case skillRefreshBlockedOrigin:
		resp.Diagnostics.AddAttributeWarning(path.Root("source"), skillImportOriginSummary,
			skillImportOriginDetail(state.Slug.ValueString(), recorded, accepted)+
				"\n\nAs planned, this apply will fail.")
	default:
		resp.Diagnostics.Append(skillImportUnexpectedAction(action.kind))
	}
}

// checkSkillImportReplace refuses a replacement that would delete work done in
// Botyard, unless the user set `force = true`.
func checkSkillImportReplace(plan, state SkillImportResourceModel, recorded skillImportRecord, accepted skillImportAccepted) diag.Diagnostics {
	var diags diag.Diagnostics
	if plan.Force.ValueBool() || (recorded.attached && accepted.originIs(recorded)) {
		return diags
	}
	reason := "has content that was written in Botyard"
	if recorded.attached {
		reason = "was pointed at a different source in Botyard"
	}
	diags.AddAttributeError(path.Root("name"), "Renaming would delete the skill's changes",
		fmt.Sprintf("Skill %q %s. Changing `name` from %q to %q replaces the skill, which deletes those changes.\n\n"+
			"Set `force = true` (as a known value) on this resource to accept that, or run `terraform state rm` on "+
			"it to leave the skill as it is.",
			state.Slug.ValueString(), reason, state.Name.ValueString(), plan.Name.ValueString()))
	return diags
}

// plannedSkillImportRefresh reports whether an apply of plan over state needs
// to call /refresh. It is pure so it can be unit-tested without a plan.
func plannedSkillImportRefresh(plan, state SkillImportResourceModel, accepted skillImportAccepted) bool {
	recorded := skillImportRecordFromState(state)
	if !recorded.attached {
		return true // no source, for example adopted by `terraform import`
	}
	if !plan.Source.Equal(state.Source) || !accepted.originIs(recorded) {
		return true
	}
	return skillImportRefDrifted(plan.Source.ValueString(), recorded, accepted)
}

// skillImportRefDrifted reports whether the ref pinned in source disagrees
// with the ref the server has recorded. It only judges sources whose ref is
// unambiguous from the string: a `#ref` fragment, or no ref at all on a
// non-URL source. A github.com `/tree/<ref>` URL is left alone, because a ref
// containing `/` cannot be split from the path without the repository.
func skillImportRefDrifted(source string, recorded skillImportRecord, accepted skillImportAccepted) bool {
	parsed := parseSkillImportSource(source)
	if parsed.ref != nil {
		return !refMatches(*parsed.ref, recorded, accepted)
	}
	if strings.Contains(strings.ToLower(parsed.head), "://") {
		return false
	}
	return recorded.ref != nil
}

// refMatches reports whether the skill is already at ref, under that name or
// under another name for the same commit that an earlier apply settled on.
func refMatches(ref string, recorded skillImportRecord, accepted skillImportAccepted) bool {
	return (recorded.ref != nil && *recorded.ref == ref) || accepted.settled(ref, recorded)
}

func markSkillImportRefreshUnknown(ctx context.Context, resp *resource.ModifyPlanResponse) {
	for _, name := range provenanceAttrs {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(name), types.StringUnknown())...)
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("files"),
		types.ListUnknown(skillImportFileObjectType()))...)
}

func (r *SkillImportResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan SkillImportResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	body := client.SkillImportRequest{Source: plan.Source.ValueString()}
	if !plan.Name.IsNull() && !plan.Name.IsUnknown() {
		name := plan.Name.ValueString()
		body.Name = &name
	}
	apiResp, err := r.data.client.ImportSkillV1OrgsOrgIdSkillsImportPostWithResponse(ctx, r.data.orgID, body)
	if err != nil {
		resp.Diagnostics.AddError("Error importing skill", err.Error())
		return
	}
	if apiResp.JSON201 == nil {
		resp.Diagnostics.AddError("Unexpected response importing skill",
			fmt.Sprintf("Import of %q returned HTTP %d: %s", plan.Source.ValueString(),
				apiResp.StatusCode(), describeAPIError(apiResp.Body)))
		return
	}
	resp.Diagnostics.Append(mapSkillImport(apiResp.JSON201, &plan)...)
	resp.Diagnostics.Append(saveSkillImportAccepted(ctx, resp.Private,
		acceptSkillImport(plan.Source.ValueString(), skillImportRecordFromResponse(apiResp.JSON201)))...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *SkillImportResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state SkillImportResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	skill, found, diags := r.getSkill(ctx, state.Slug.ValueString())
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(mapSkillImport(skill, &state)...)
	// After `terraform import` there is no configured source in state yet;
	// rebuild one from the recorded provenance so the first plan is clean
	// when the configuration uses the same form.
	if state.Source.IsNull() && skill.Source != nil {
		if rebuilt, ok := skillImportSourceFromProvenance(skill.Source); ok {
			state.Source = types.StringValue(rebuilt)
			resp.Diagnostics.Append(saveSkillImportAccepted(ctx, resp.Private,
				acceptSkillImport(rebuilt, skillImportRecordFromResponse(skill)))...)
		} else {
			resp.Diagnostics.AddWarning("Cannot express the skill's source",
				fmt.Sprintf("Skill %q was imported from path %q, which contains a character the source "+
					"grammar cannot express ('#' or whitespace). `source` is left unset, so the next apply "+
					"re-points the skill at the configured source and needs `force = true`.",
					skill.Slug, derefString(skill.Source.Path)))
		}
	}
	if state.Force.IsNull() {
		state.Force = types.BoolValue(false)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *SkillImportResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state SkillImportResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	slug := state.Slug.ValueString()
	accepted, diags := loadSkillImportAccepted(ctx, req.Private, state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Terraform stops a late rename before it gets here. The API cannot rename on
	// refresh, so if one ever arrives, failing is the only honest answer.
	if !plan.Name.IsUnknown() && !plan.Name.Equal(state.Name) {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Skill name changed during apply",
			fmt.Sprintf("`name` became %q after the plan was made, and a skill named %q can only be renamed by "+
				"replacing it. Nothing was changed. Run `terraform plan` again.",
				plan.Name.ValueString(), state.Name.ValueString()))
		return
	}

	// Decide against the skill as it is now, not as it was at plan time: the
	// question "does this apply overwrite someone's edit?" must be answered as
	// close to the write as possible.
	current, found, diags := r.getSkill(ctx, slug)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.Diagnostics.AddError("Skill no longer exists",
			fmt.Sprintf("Skill %q was deleted outside Terraform. Run `terraform apply` again to re-import it.", slug))
		return
	}

	recorded := skillImportRecordFromResponse(current)
	action := decideSkillImportRefresh(plan, state, recorded, accepted, plan.Force.ValueBool())
	result := current
	switch action.kind {
	case skillRefreshNone:
		if !plan.CommitSHA.IsUnknown() {
			// The plan promised to keep these values. Botyard may have synced the
			// skill since, and returning that would fail the apply as an
			// inconsistent result. The next read picks it up.
			resp.Diagnostics.Append(saveSkillImportAccepted(ctx, resp.Private,
				acceptSkillImport(plan.Source.ValueString(), recorded))...)
			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
			return
		}
	case skillRefreshRef, skillRefreshRepoint:
		refreshed, rdiags := r.refresh(ctx, slug, plan.Source.ValueString(), action.body)
		resp.Diagnostics.Append(rdiags...)
		if resp.Diagnostics.HasError() {
			return
		}
		if after := skillImportRecordFromResponse(refreshed); action.kind == skillRefreshRef && !accepted.originIs(after) {
			// Someone re-pointed the skill between our GET and the refresh. Leave
			// state alone, so the next plan reports it.
			resp.Diagnostics.AddAttributeError(path.Root("source"), skillImportOriginSummary,
				skillImportOriginDetail(slug, after, accepted))
			return
		}
		result = refreshed
	case skillRefreshBlockedDetached:
		resp.Diagnostics.Append(skillImportNoSourceError(slug, plan.Source.ValueString()))
		return
	case skillRefreshBlockedRepoint:
		resp.Diagnostics.AddAttributeError(path.Root("source"), "Changing the skill's source needs force",
			skillImportRepointDetail(slug, plan.Source.ValueString()))
		return
	case skillRefreshBlockedOrigin:
		resp.Diagnostics.AddAttributeError(path.Root("source"), skillImportOriginSummary,
			skillImportOriginDetail(slug, recorded, accepted))
		return
	default:
		resp.Diagnostics.Append(skillImportUnexpectedAction(action.kind))
		return
	}
	resp.Diagnostics.Append(mapSkillImport(result, &plan)...)
	resp.Diagnostics.Append(saveSkillImportAccepted(ctx, resp.Private,
		acceptSkillImport(plan.Source.ValueString(), skillImportRecordFromResponse(result)))...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *SkillImportResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state SkillImportResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	slug := state.Slug.ValueString()

	// The plan was approved for the skill it showed. Look again whatever `force`
	// says: state holds its previous value, and it never covered a later change.
	skill, found, diags := r.getSkill(ctx, slug)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() || !found {
		return
	}
	if change := skillImportChangedSince(state, skill); change != "" {
		resp.Diagnostics.AddError("Skill changed after the plan was made",
			fmt.Sprintf("Skill %q %s since Terraform last read it, so it was not deleted. "+
				"Run Terraform again with refresh enabled to see the change and decide.", slug, change))
		return
	}

	status, body, err := r.data.client.DeleteSkill(ctx, r.data.orgID, slug)
	if err != nil {
		resp.Diagnostics.AddError("Error deleting skill", err.Error())
		return
	}
	if !skillDeleteStatusAccepted(status) {
		resp.Diagnostics.AddError("Unexpected response deleting skill",
			fmt.Sprintf("Delete returned HTTP %d: %s", status, describeAPIError(body)))
	}
}

// skillImportChangedSince says what someone did to the skill after Terraform
// read it into state, or "" when it is still the skill the plan was made for.
func skillImportChangedSince(state SkillImportResourceModel, skill *client.SkillResponse) string {
	planned, current := skillImportRecordFromState(state), skillImportRecordFromResponse(skill)
	switch {
	case skill.Id != state.ID.ValueString():
		return "was replaced by another skill"
	case planned.attached && !current.attached:
		return "lost its source"
	case planned.attached != current.attached || planned.url != current.url || planned.path != current.path:
		return "was given another source"
	default:
		return ""
	}
}

// ImportState imports an existing custom skill by slug. Read then fills every
// provenance attribute and, for a skill that is attached to a source, `source`.
func (r *SkillImportResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("slug"), req, resp)
}

// getSkill GETs a skill by slug. found is false on 404. A non-custom skill is
// an error: the API refuses to refresh or delete it.
func (r *SkillImportResource) getSkill(ctx context.Context, slug string) (*client.SkillResponse, bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	apiResp, err := r.data.client.GetSkillV1OrgsOrgIdSkillsSkillSlugGetWithResponse(ctx, r.data.orgID, slug)
	if err != nil {
		diags.AddError("Error reading skill", err.Error())
		return nil, false, diags
	}
	if apiResp.StatusCode() == 404 {
		return nil, false, diags
	}
	if apiResp.JSON200 == nil {
		diags.AddError("Unexpected response reading skill",
			fmt.Sprintf("Read returned HTTP %d: %s", apiResp.StatusCode(), describeAPIError(apiResp.Body)))
		return nil, false, diags
	}
	diags.Append(checkSkillManageable(apiResp.JSON200)...)
	return apiResp.JSON200, true, diags
}

func (r *SkillImportResource) refresh(ctx context.Context, slug, source string, body client.SkillRefreshRequest) (*client.SkillResponse, diag.Diagnostics) {
	var diags diag.Diagnostics
	apiResp, err := r.data.client.RefreshSkillV1OrgsOrgIdSkillsSkillSlugRefreshPostWithResponse(ctx, r.data.orgID, slug, body)
	if err != nil {
		diags.AddError("Error refreshing skill", err.Error())
		return nil, diags
	}
	if apiResp.StatusCode() == 409 && !skillImportSourceChanged(apiResp.Body) {
		// The skill lost its source between our GET and the refresh.
		diags.Append(skillImportNoSourceError(slug, source))
		return nil, diags
	}
	if apiResp.JSON200 == nil {
		diags.AddError("Unexpected response refreshing skill",
			fmt.Sprintf("Refresh of %q returned HTTP %d: %s", slug, apiResp.StatusCode(), describeAPIError(apiResp.Body)))
		return nil, diags
	}
	return apiResp.JSON200, diags
}

// skillImportSourceChanged reports the API's other 409: someone changed the
// skill's source while the refresh was fetching. Its message says what to do,
// and `force` is not it.
func skillImportSourceChanged(body []byte) bool {
	return apiErrorCode(body) == "skill_source_changed"
}

func skillImportNoSourceError(slug, source string) diag.Diagnostic {
	return diag.NewAttributeErrorDiagnostic(path.Root("source"), skillImportNoSourceSummary,
		skillImportNoSourceDetail(slug, source))
}

const skillImportNoSourceSummary = "Skill has no source"

func skillImportNoSourceDetail(slug, source string) string {
	return fmt.Sprintf("Skill %q is not attached to a source, so its content was written in Botyard. "+
		"Terraform will not overwrite that content by default.\n\n"+
		"To replace it, set `force = true` on this resource and apply again. The skill is then attached to "+
		"%q, keeping its id and bot assignments. Remove `force` again afterwards.\n\n"+
		"To keep the content, run `terraform state rm` on this resource and remove it from your "+
		"configuration. The skill then stays in the catalogue, unmanaged.", slug, source)
}

// skillImportRepointDetail explains why a re-point needs `force`. The API only
// replaces a skill's recorded origin under force, and force also replaces a
// source someone else set after this provider last read the skill. The user has
// to accept that explicitly rather than the provider accepting it for them.
func skillImportRepointDetail(slug, source string) string {
	return fmt.Sprintf("Pointing skill %q at %q changes its repository, path or skill name, or drops its "+
		"`#ref`. The API calls that re-pointing, and allows it only with `force`. Force would also replace a "+
		"source that someone else set after Terraform last read the skill, so Terraform will not send it "+
		"unless you ask.\n\n"+
		"Set `force = true` on this resource for this apply, then remove it. The skill keeps its id and bot "+
		"assignments. To only move to a different version of the same source, change just the `#ref`: that "+
		"needs no force.", slug, source)
}

const skillImportOriginSummary = "Skill's source was changed in Botyard"

func skillImportOriginDetail(slug string, recorded skillImportRecord, accepted skillImportAccepted) string {
	return fmt.Sprintf("Terraform applied skill %q from %s, but it now comes from %s. Terraform will not replace "+
		"that source, or update the skill from it, unless you ask.\n\n"+
		"Set `force = true` on this resource to put the configured source back, then remove it. To keep the new "+
		"source, change `source` to match it and apply once with `force = true`.",
		slug, describeSkillOrigin(accepted.URL, accepted.Path), describeSkillOrigin(recorded.url, recorded.path))
}

func describeSkillOrigin(url, dir string) string {
	if url == "" {
		return "no recorded source"
	}
	if dir == "" {
		return url
	}
	return fmt.Sprintf("%s (path %q)", url, dir)
}

func skillImportUnexpectedAction(kind skillRefreshKind) diag.Diagnostic {
	return diag.NewErrorDiagnostic("Unexpected refresh decision",
		fmt.Sprintf("Refresh decision %d is not handled, so nothing was sent. This is a bug in the provider.", kind))
}

type skillRefreshKind int

const (
	// skillRefreshNone: the server already matches the configuration.
	skillRefreshNone skillRefreshKind = iota
	// skillRefreshRef: same coordinate, new ref — POST {ref}.
	skillRefreshRef
	// skillRefreshRepoint: different coordinate, force is on — POST {source, force}.
	skillRefreshRepoint
	// skillRefreshBlockedDetached: no source and force is off — fail the apply.
	skillRefreshBlockedDetached
	// skillRefreshBlockedRepoint: a re-point and force is off — fail the apply.
	skillRefreshBlockedRepoint
	// skillRefreshBlockedOrigin: re-pointed outside Terraform and force is off.
	skillRefreshBlockedOrigin
)

// skillImportRecord is the provenance a refresh decision is made against.
// attached is false for a skill with no source.
type skillImportRecord struct {
	attached  bool
	url, path string
	ref       *string
	commit    string
}

func skillImportRecordFromResponse(s *client.SkillResponse) skillImportRecord {
	if s.Source == nil {
		return skillImportRecord{}
	}
	return skillImportRecord{
		attached: true, url: s.Source.Url, path: derefString(s.Source.Path),
		ref: s.Source.Ref, commit: s.Source.CommitSha,
	}
}

func skillImportRecordFromState(m SkillImportResourceModel) skillImportRecord {
	if m.CommitSHA.IsNull() || m.CommitSHA.IsUnknown() {
		return skillImportRecord{}
	}
	return skillImportRecord{
		attached: true, url: m.SourceURL.ValueString(), path: m.Path.ValueString(),
		ref: m.Ref.ValueStringPointer(), commit: m.CommitSHA.ValueString(),
	}
}

type skillRefreshAction struct {
	kind skillRefreshKind
	body client.SkillRefreshRequest
}

// decideSkillImportRefresh picks the /refresh call an update needs. recorded is
// the skill's provenance: from a GET immediately before the write at apply
// time, or from state at plan time.
//
//   - No source: only force may overwrite the content, by attaching the skill
//     to the configured source. Without force, the apply is blocked.
//   - Re-pointed outside Terraform since the last apply: `{ref}` would then
//     fetch from the wrong repository, so only force may put the source back.
//   - Same coordinate as last applied (repository/path/skill name unchanged):
//     send only `{ref}`. The server re-resolves its recorded repository and
//     path at the new ref, and no-ops if the commit is unchanged.
//   - Anything else — a new repository/path/skill, or a `#ref` removed to go
//     back to the default branch (a null `ref` means "the recorded ref" to
//     the API) — is a re-point, which the API only performs with force. It is
//     sent only when the user set `force = true`; otherwise the apply is blocked.
//
// The commit never counts: Botyard moves it along the ref by itself.
func decideSkillImportRefresh(plan, state SkillImportResourceModel, recorded skillImportRecord, accepted skillImportAccepted, force bool) skillRefreshAction {
	desired := plan.Source.ValueString()
	if !recorded.attached {
		if !force {
			return skillRefreshAction{kind: skillRefreshBlockedDetached}
		}
		return repointAction(desired)
	}
	repoint := func() skillRefreshAction {
		if !force {
			return skillRefreshAction{kind: skillRefreshBlockedRepoint}
		}
		return repointAction(desired)
	}

	if state.Source.IsNull() || state.Source.IsUnknown() {
		// Adopted by import, and the source could not be rebuilt.
		return repoint()
	}
	next := parseSkillImportSource(desired)
	prev := parseSkillImportSource(state.Source.ValueString())
	if next.head != prev.head || next.skill != prev.skill {
		return repoint()
	}
	if !accepted.originIs(recorded) {
		if !force {
			return skillRefreshAction{kind: skillRefreshBlockedOrigin}
		}
		return repointAction(desired)
	}

	switch {
	case next.ref != nil && !refMatches(*next.ref, recorded, accepted):
		ref := *next.ref
		return skillRefreshAction{kind: skillRefreshRef, body: client.SkillRefreshRequest{Ref: &ref}}
	case next.ref == nil && prev.ref != nil:
		return repoint()
	case next.ref == nil && recorded.ref != nil && !strings.Contains(strings.ToLower(next.head), "://"):
		// Pinned out of band; config wants the default branch.
		return repoint()
	}
	return skillRefreshAction{kind: skillRefreshNone}
}

// repointAction is only reached when the user set `force = true`.
func repointAction(source string) skillRefreshAction {
	s := source
	force := true
	return skillRefreshAction{kind: skillRefreshRepoint, body: client.SkillRefreshRequest{Source: &s, Force: &force}}
}

// parsedSkillSource is the part of the server's reference grammar the provider
// needs to classify a change (core/.../skill_import/source.py::_split_fragment).
type parsedSkillSource struct {
	head  string  // everything before the first '#'
	ref   *string // the fragment ref, nil when absent or empty
	skill string  // the fragment's '@skill' selector, "" when absent
}

// parseSkillImportSource mirrors the server's _split_fragment: split on the
// first '#', then split the fragment on the first '@', percent-decoding both.
func parseSkillImportSource(source string) parsedSkillSource {
	head, fragment, found := strings.Cut(strings.TrimSpace(source), "#")
	out := parsedSkillSource{head: strings.TrimPrefix(head, "github:")}
	if !found || fragment == "" {
		return out
	}
	ref, skill, hasSkill := strings.Cut(fragment, "@")
	if ref != "" {
		decoded := unquoteSkillRef(ref)
		out.ref = &decoded
	}
	if hasSkill {
		out.skill = unquoteSkillRef(skill)
	}
	return out
}

// unquoteSkillRef matches Python's urllib.parse.unquote closely enough for
// refs: invalid escapes are left as they are rather than rejected.
func unquoteSkillRef(s string) string {
	if decoded, err := url.PathUnescape(s); err == nil {
		return decoded
	}
	return s
}

// skillImportSourceFromProvenance rebuilds a source reference from recorded
// provenance: `owner/repo[/path][#ref]`. The path form is used (not
// `@skill-name`) because the path is what the server pins to.
//
// The server never percent-decodes the part before '#' (source.py only
// unquotes the fragment), so a path is written as it is: '@' and '%' in a
// path segment round-trip literally. A path containing '#' or whitespace
// cannot be expressed at all — '#' would start the fragment, whitespace is
// rejected — so ok is false and the caller must not guess.
func skillImportSourceFromProvenance(src *client.SkillSourceResponse) (source string, ok bool) {
	repo := strings.TrimSuffix(src.Url, "/")
	repo = strings.TrimSuffix(repo, ".git")
	if u, err := url.Parse(repo); err == nil && u.Host != "" {
		repo = strings.TrimPrefix(u.Path, "/")
	}
	out := repo
	if src.Path != nil && strings.Trim(*src.Path, "/") != "" {
		p := strings.Trim(*src.Path, "/")
		if strings.ContainsRune(p, '#') || strings.IndexFunc(p, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) >= 0 {
			return "", false
		}
		out += "/" + p
	}
	if src.Ref != nil && *src.Ref != "" {
		out += "#" + escapeSkillRef(*src.Ref)
	}
	return out, true
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// escapeSkillRef escapes only the characters the fragment grammar treats as
// delimiters, so common refs like `release/v2` stay readable.
func escapeSkillRef(ref string) string {
	return strings.NewReplacer("%", "%25", "#", "%23", "@", "%40").Replace(ref)
}

// mapSkillImport writes an API SkillResponse into the resource model. It never
// touches `source` or `force`: those belong to the configuration.
func mapSkillImport(s *client.SkillResponse, m *SkillImportResourceModel) diag.Diagnostics {
	m.ID = types.StringValue(s.Id)
	m.Slug = types.StringValue(s.Slug)
	m.Name = types.StringValue(s.Name)
	m.Summary = types.StringValue(s.Summary)
	m.Scope = types.StringValue(string(s.Scope))

	files, diags := skillImportFilesValue(s.Files)
	m.Files = files

	if s.Source == nil {
		m.SourceKind = types.StringNull()
		m.SourceURL = types.StringNull()
		m.Ref = types.StringNull()
		m.Path = types.StringNull()
		m.CommitSHA = types.StringNull()
		m.ImportedAt = types.StringNull()
		return diags
	}
	m.SourceKind = types.StringValue(string(s.Source.Kind))
	m.SourceURL = types.StringValue(s.Source.Url)
	m.Ref = types.StringPointerValue(s.Source.Ref)
	m.Path = types.StringPointerValue(s.Source.Path)
	m.CommitSHA = types.StringValue(s.Source.CommitSha)
	m.ImportedAt = types.StringValue(s.Source.ImportedAt.UTC().Format(time.RFC3339))
	return diags
}
