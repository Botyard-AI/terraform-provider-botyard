package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

var (
	_ resource.Resource                   = (*BotToolPolicyResource)(nil)
	_ resource.ResourceWithConfigure      = (*BotToolPolicyResource)(nil)
	_ resource.ResourceWithImportState    = (*BotToolPolicyResource)(nil)
	_ resource.ResourceWithValidateConfig = (*BotToolPolicyResource)(nil)
)

// BotToolPolicyResource manages one bot's policy for one policed tool
// (send_email, sudo_exec or process_start): which calls of that tool the bot
// may make, and what a call no rule allows gets (PlatDev #5805/#5910).
//
// The API stores at most one policy per (bot, tool) and replaces it whole on
// every save, guarded by an optimistic `expected_revision`. The resource keeps
// the revision it last read in state and sends it back on create and update,
// so a change made outside Terraform since the last refresh fails the apply
// with 409 instead of being silently overwritten. Delete has no such guard:
// the API's delete takes no revision, so destroy removes whatever policy is
// stored when it runs.
type BotToolPolicyResource struct {
	data *providerData
}

// NewBotToolPolicyResource is the resource factory registered with the provider.
func NewBotToolPolicyResource() resource.Resource {
	return &BotToolPolicyResource{}
}

func (r *BotToolPolicyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bot_tool_policy"
}

func emptyStringSetDefault() types.Set {
	return types.SetValueMust(types.StringType, []attr.Value{})
}

func (r *BotToolPolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a bot's **tool policy** for one tool: which calls of `send_email`, `sudo_exec` " +
			"or `process_start` the bot may make, and what a call no rule allows gets (`fallback`). A policy limits " +
			"a tool the bot has; it never grants one. Requires a plan with tool policies (Enterprise).\n\n" +
			"Use one resource per bot and tool, and set exactly the block that matches `tool`. Omit the ask list to read it without managing it; set it to `[]` to clear it. Terraform manages the rest of the policy. Destroy or replacement deletes **all** rules, including omitted ask lists.\n\n" +
			"Explicit prohibitions take precedence, then ask rules, allow rules and finally the fallback. With `fallback = \"allow\"`, unmatched calls pass: ask rules are not a security boundary.\n\n" +
			"**Changes made outside Terraform.** Choosing *Always allow* on an approval card adds a rule to the " +
			"stored policy. The next plan shows it as drift and would remove it: add the rule to configuration to " +
			"keep it. If the policy changes between plan and apply, creating or updating the resource fails with a " +
			"conflict instead of overwriting the change; run `terraform apply` again to plan against the new " +
			"version. Destroying or replacing the resource has no such check: it removes the bot's current policy " +
			"for the tool, including changes made after the plan, and until a new policy is saved that tool's " +
			"calls are no longer limited.\n\n" +
			"**Who may change it.** Writes need someone who manages the bot: its owner, or the API key that " +
			"created it. An API key cannot change the policies of bots created in the Botyard app or with another " +
			"key, even if the key's organization role is owner. A bot can never change tool policies.\n\n" +
			"`status` describes the saved configuration, never whether a runtime enforces it.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "`<bot_slug>/<tool>`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"bot_slug": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Slug of the bot the policy limits. Changing it forces replacement.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"tool": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The tool the policy limits: `send_email`, `sudo_exec` or `process_start`. Set the " +
					"block of the same name. Changing it forces replacement.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.OneOf(policedTools...)},
			},
			"enabled": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
				MarkdownDescription: "Whether the policy applies. `false` keeps the rules but allows every call. " +
					"Defaults to `true`.",
			},
			"fallback": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "What a call no rule allows gets: `block` refuses it, `ask` sends it to a person " +
					"to approve, `allow` permits it.",
				Validators: []validator.String{stringvalidator.OneOf("block", "ask", "allow")},
			},
			"send_email":    sendEmailPolicySchema(),
			"sudo_exec":     sudoExecPolicySchema(),
			"process_start": processStartPolicySchema(),
			"revision": schema.Int64Attribute{
				Computed: true,
				MarkdownDescription: "Version of the stored policy. Changes on every write. Create and update send " +
					"it back, so a change made outside Terraform is not overwritten; destroy does not check it.",
			},
			"status": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "What the saved configuration says: `enabled`; `off` (`enabled = false`); or " +
					"`paused` (enabled, but the bot does not have the tool, so the policy applies once it is " +
					"assigned). It does not report whether a runtime enforces the policy.",
			},
		},
	}
}

func sendEmailPolicySchema() schema.SingleNestedAttribute {
	allowList := func(what string, v validator.String) schema.SetAttribute {
		return schema.SetAttribute{
			Optional:            true,
			Computed:            true,
			ElementType:         types.StringType,
			Default:             setdefault.StaticValue(emptyStringSetDefault()),
			MarkdownDescription: what + " Lower-case.",
			Validators: []validator.Set{
				setvalidator.SizeAtMost(toolPolicyMaxRules),
				setvalidator.ValueStringsAre(v),
			},
		}
	}
	return schema.SingleNestedAttribute{
		Optional: true,
		MarkdownDescription: "Rules for `send_email`: the recipients the bot may address. An allow rule applies when " +
			"every recipient in a checked header matches at least one allow rule and the call stays within " +
			"`max_recipients`. Otherwise the fallback applies unless blocked or sent for approval.",
		Attributes: map[string]schema.Attribute{
			"ask_rules": schema.ListNestedAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Ask for these recipients in **any** header, even unchecked ones. While set and nonempty, non-plain addresses also ask. Omit to preserve; `[]` clears.",
				Validators:          []validator.List{listvalidator.SizeAtMost(toolPolicyMaxRules), listvalidator.NoNullValues()},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"kind": schema.StringAttribute{
							Required:            true,
							MarkdownDescription: "`address`, `domain`, `domain_and_subdomains` or `org_members`.",
							Validators:          []validator.String{stringvalidator.OneOf(emailRuleAddress, emailRuleDomain, emailRuleDomainAndSubdomains, emailRuleOrgMembers)},
						},
						"address": schema.StringAttribute{
							Optional:            true,
							MarkdownDescription: "Required only for `address`: one lower-case email address.",
							Validators:          []validator.String{policyAddressValidator},
						},
						"domain": schema.StringAttribute{
							Optional:            true,
							MarkdownDescription: "Required only for `domain` and `domain_and_subdomains`: a lower-case domain.",
							Validators:          []validator.String{policyDomainValidator},
						},
					},
				},
			},
			"checked_headers": schema.SetAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				Default: setdefault.StaticValue(types.SetValueMust(types.StringType, []attr.Value{
					types.StringValue("to"), types.StringValue("cc"), types.StringValue("bcc"),
				})),
				MarkdownDescription: "Headers checked against allow rules: any of `to`, `cc`, `bcc`. " +
					"Ask rules still check every header. Defaults to all three.",
				Validators: []validator.Set{
					setvalidator.SizeAtLeast(1),
					setvalidator.ValueStringsAre(stringvalidator.OneOf("to", "cc", "bcc")),
				},
			},
			"max_recipients": schema.Int64Attribute{
				Optional:            true,
				MarkdownDescription: "Most recipients per email across To, CC and BCC (1–50). Unset for no extra cap.",
				Validators:          []validator.Int64{int64validator.Between(1, toolPolicyMaxEmailRecipient)},
			},
			"allow_org_members": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				MarkdownDescription: "Allow the address of any current member of the bot's organization.",
			},
			"allowed_addresses": allowList("Exact addresses the bot may send to. `jane+x@acme.com` is a "+
				"different address from `jane@acme.com`.", policyAddressValidator),
			"allowed_domains": allowList("Domains whose every address is allowed. Subdomains do not match.",
				policyDomainValidator),
			"allowed_domains_and_subdomains": allowList("Domains whose every address, and every address at any "+
				"subdomain, is allowed. Write `acme.com`, not `*.acme.com`.", policyDomainValidator),
		},
	}
}

func sudoArgsSchema() schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Required:            true,
		MarkdownDescription: "Which arguments match.",
		Attributes: map[string]schema.Attribute{
			"kind": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "`any`: any arguments. `none`: no arguments. `subcommand`: " +
					"the first argument is one of `subcommands`. `exact`: exactly `values`, " +
					"in order.",
				Validators: []validator.String{stringvalidator.OneOf(sudoArgsKinds...)},
			},
			"subcommands": schema.SetAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "For `subcommand`: the matching first arguments, e.g. `[\"restart\", \"status\"]`.",
				Validators: []validator.Set{
					setvalidator.SizeBetween(1, toolPolicyMaxRuleListItems),
					setvalidator.ValueStringsAre(ruleStringValidator),
				},
			},
			"then_glob": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "For `subcommand`: when set, exactly one more argument must " +
					"follow, matching this glob (`*`, `?`, `[...]`; case-sensitive; `*` also " +
					"matches `/`). Unset: anything may follow.",
				Validators: []validator.String{ruleStringValidator},
			},
			"values": schema.ListAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "For `exact`: the exact argument list. Use `kind = \"none\"` for no arguments.",
				Validators: []validator.List{
					listvalidator.SizeBetween(1, toolPolicyMaxRuleListItems),
					listvalidator.ValueStringsAre(ruleStringValidator),
				},
			},
		},
	}
}

func sudoExecPolicySchema() schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional:            true,
		MarkdownDescription: "Rules for `sudo_exec`: the commands the bot may run as root.",
		Attributes: map[string]schema.Attribute{
			"ask_commands": schema.ListNestedAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Ask before matching commands, even when allowed. Forbidden flags still block. Omit to preserve; `[]` clears.",
				Validators:          []validator.List{listvalidator.SizeAtMost(toolPolicyMaxRules), listvalidator.NoNullValues()},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"program": schema.StringAttribute{
							Required:            true,
							MarkdownDescription: "An absolute path or a bare name matching in **any** directory.",
							Validators:          []validator.String{sudoProgramValidator},
						},
						"args": sudoArgsSchema(),
					},
				},
			},
			"commands": schema.ListNestedAttribute{
				Required:            true,
				MarkdownDescription: "Commands the bot may run as root. Any matching command supplies an allow rule.",
				Validators:          []validator.List{listvalidator.SizeAtMost(toolPolicyMaxRules)},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"program": schema.StringAttribute{
							Required: true,
							MarkdownDescription: "Absolute path, matched exactly, or a bare name. A bare name also " +
								"matches that name under each directory of sudo's secure path " +
								"(`/usr/local/sbin`, `/usr/local/bin`, `/usr/sbin`, `/usr/bin`, `/sbin`, `/bin`).",
							Validators: []validator.String{sudoProgramValidator},
						},
						"args": sudoArgsSchema(),
						"forbidden_flags": schema.SetAttribute{
							Optional:    true,
							Computed:    true,
							ElementType: types.StringType,
							Default:     setdefault.StaticValue(emptyStringSetDefault()),
							MarkdownDescription: "Flags this command never allows, e.g. `[\"--force\", \"-f\"]`. A long " +
								"flag also catches `--flag=value` and abbreviations of it; a single-letter flag also " +
								"catches clustered short flags such as `-rf`.",
							Validators: []validator.Set{
								setvalidator.SizeAtMost(toolPolicyMaxRuleListItems),
								setvalidator.ValueStringsAre(forbiddenFlagValidator),
							},
						},
						"max_args": schema.Int64Attribute{
							Optional:            true,
							MarkdownDescription: "Most arguments this command allows (0–10000). Unset for no cap.",
							Validators:          []validator.Int64{int64validator.Between(0, toolPolicyMaxArgsLimit)},
						},
					},
				},
			},
		},
	}
}

func processStartPolicySchema() schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional:            true,
		MarkdownDescription: "Rules for native `process_start`: the programs the bot may run.",
		Attributes: map[string]schema.Attribute{
			"ask_programs": schema.ListAttribute{
				Optional:            true,
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "Ask for these absolute paths or bare names in any directory, including programs started by `env`. A nonempty list also asks for shell mode and opaque `env` calls. Omit to preserve; `[]` clears.",
				Validators:          []validator.List{listvalidator.SizeAtMost(toolPolicyMaxRules), listvalidator.NoNullValues(), listvalidator.UniqueValues(), listvalidator.ValueStringsAre(sudoProgramValidator)},
			},
			"programs": schema.SetAttribute{
				Required:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Canonical absolute paths of the programs the bot may run, matched exactly " +
					"(no `.`, `..`, `//` or trailing `/`).",
				Validators: []validator.Set{
					setvalidator.SizeAtMost(toolPolicyMaxRules),
					setvalidator.ValueStringsAre(processProgramValidator),
				},
			},
			"allow_shells": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "Allow shell mode: a `shell` script, a `command` whose program is a shell, or " +
					"loading the user's shell startup files. When enabled, shell mode bypasses the `programs` allow list, " +
					"but a nonempty `ask_programs` still requires approval. Defaults to `false`.",
			},
			"allowed_env_names": schema.SetAttribute{
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				Default:     setdefault.StaticValue(emptyStringSetDefault()),
				MarkdownDescription: "Environment variables a call may set, by exact name, through env assignments or " +
					"secret leases. Each one lets every allowed program read a value the bot controls, and some " +
					"(`LD_PRELOAD`, `BASH_ENV`, `GIT_SSH_COMMAND`...) make a program run other code: name only " +
					"variables that are plain data to all of them, such as an API key.",
				Validators: []validator.Set{
					setvalidator.SizeAtMost(toolPolicyMaxRuleListItems),
					setvalidator.ValueStringsAre(envNameValidator),
				},
			},
		},
	}
}

func (r *BotToolPolicyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ValidateConfig checks what single attributes cannot: that exactly the block
// matching `tool` is set, the per-kind fields of a sudo argument matcher, and
// the API's cap on send_email rules across all four allow-lists. Values still
// unknown here are checked again on the final plan before anything is saved.
func (r *BotToolPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m BotToolPolicyResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	validateToolPolicyShape(ctx, &m, false, &resp.Diagnostics)
}

// validateToolPolicyShape holds the cross-attribute checks. With final false
// (ValidateConfig, at plan time) a value that is still unknown is skipped: it
// may resolve to anything. With final true (create and update, on the plan
// just before the save) every value must be known, and the checks run on what
// the values resolved to, so a value that is only known during apply cannot
// carry a conflicting rule block or matcher field past validation.
func validateToolPolicyShape(ctx context.Context, m *BotToolPolicyResourceModel, final bool, diags *diag.Diagnostics) {
	unresolved := func(at path.Path, v attr.Value) bool {
		if !v.IsUnknown() {
			return false
		}
		if final {
			diags.AddAttributeError(at, "Value unknown at apply",
				"The value is still unknown while saving the tool policy, so its rules cannot be checked. "+
					"This is a bug in the provider.")
		}
		return true
	}
	if unresolved(path.Root("tool"), m.Tool) || m.Tool.IsNull() {
		return
	}
	tool := m.Tool.ValueString()
	if !oneOfStr(tool, policedTools...) {
		return // the attribute validator reports it
	}
	blocks := map[string]types.Object{
		toolPolicySendEmail:    m.SendEmail,
		toolPolicySudoExec:     m.SudoExec,
		toolPolicyProcessStart: m.ProcessStart,
	}
	for _, name := range policedTools {
		obj := blocks[name]
		if unresolved(path.Root(name), obj) {
			continue
		}
		switch {
		case name == tool && obj.IsNull():
			diags.AddAttributeError(path.Root(name), "Missing tool policy rules",
				fmt.Sprintf("tool = %q needs a `%s` block with its rules.", tool, name))
		case name != tool && !obj.IsNull():
			diags.AddAttributeError(path.Root(name), "Rules for a different tool",
				fmt.Sprintf("`%s` rules cannot be set on a policy for tool %q. Use one botyard_bot_tool_policy per tool.",
					name, tool))
		}
	}
	if diags.HasError() {
		return
	}
	switch tool {
	case toolPolicySendEmail:
		validateSendEmailRules(ctx, m.SendEmail, unresolved, diags)
	case toolPolicySudoExec:
		validateSudoArgs(ctx, m.SudoExec, unresolved, diags)
	}
}

func validateSendEmailRules(ctx context.Context, obj types.Object, unresolved func(path.Path, attr.Value) bool, diags *diag.Diagnostics) {
	at := path.Root(toolPolicySendEmail)
	if unresolved(at, obj) || obj.IsNull() {
		return
	}
	var se sendEmailPolicyModel
	diags.Append(obj.As(ctx, &se, basetypes.ObjectAsOptions{UnhandledUnknownAsEmpty: true})...)
	if diags.HasError() {
		return
	}
	validateEmailAskRules(se.AskRules, unresolved, diags)
	total := 0
	for name, s := range map[string]types.Set{
		"allowed_addresses":              se.AllowedAddresses,
		"allowed_domains":                se.AllowedDomains,
		"allowed_domains_and_subdomains": se.AllowedDomainsAndSubdomains,
	} {
		if unresolved(at.AtName(name), s) {
			return
		}
		total += len(s.Elements())
	}
	if unresolved(at.AtName("allow_org_members"), se.AllowOrgMembers) {
		return
	}
	if se.AllowOrgMembers.ValueBool() {
		total++
	}
	if total > toolPolicyMaxRules {
		diags.AddAttributeError(at, "Too many send_email rules",
			fmt.Sprintf("A policy holds at most %d rules; these allow-lists add up to %d (allow_org_members counts as one).",
				toolPolicyMaxRules, total))
	}
}

func validateSudoArgs(ctx context.Context, obj types.Object, unresolved func(path.Path, attr.Value) bool, diags *diag.Diagnostics) {
	root := path.Root(toolPolicySudoExec)
	if unresolved(root, obj) || obj.IsNull() {
		return
	}
	var sx sudoExecPolicyModel
	diags.Append(obj.As(ctx, &sx, basetypes.ObjectAsOptions{UnhandledUnknownAsEmpty: true})...)
	validateCommandList(ctx, root.AtName("commands"), sx.Commands, unresolved, diags)
	validateCommandList(ctx, root.AtName("ask_commands"), sx.AskCommands, unresolved, diags)
}

func validateCommandList(ctx context.Context, atList path.Path, commands types.List, unresolved func(path.Path, attr.Value) bool, diags *diag.Diagnostics) {
	if diags.HasError() || unresolved(atList, commands) || commands.IsNull() {
		return
	}
	var cmdObjs []types.Object
	diags.Append(commands.ElementsAs(ctx, &cmdObjs, false)...)
	if diags.HasError() {
		return
	}
	for i, cmdObj := range cmdObjs {
		cmdAt := atList.AtListIndex(i)
		if unresolved(cmdAt, cmdObj) || cmdObj.IsNull() {
			continue
		}
		args := cmdObj.Attributes()["args"].(types.Object)
		at := cmdAt.AtName("args")
		if unresolved(at, args) || args.IsNull() {
			continue
		}
		var a sudoArgsModel
		diags.Append(args.As(ctx, &a, basetypes.ObjectAsOptions{UnhandledUnknownAsEmpty: true})...)
		if diags.HasError() || unresolved(at.AtName("kind"), a.Kind) || a.Kind.IsNull() {
			continue
		}
		kind := a.Kind.ValueString()
		need := func(name string, v attr.Value) {
			if !unresolved(at.AtName(name), v) && v.IsNull() {
				diags.AddAttributeError(at.AtName(name), "Missing argument matcher field",
					fmt.Sprintf("kind = %q needs `%s`.", kind, name))
			}
		}
		forbid := func(name string, v attr.Value) {
			if !unresolved(at.AtName(name), v) && !v.IsNull() {
				diags.AddAttributeError(at.AtName(name), "Field does not apply to this argument matcher",
					fmt.Sprintf("`%s` does not apply to kind = %q.", name, kind))
			}
		}
		switch kind {
		case sudoArgsSubcommand:
			need("subcommands", a.Subcommands)
			forbid("values", a.Values)
		case sudoArgsExact:
			need("values", a.Values)
			forbid("subcommands", a.Subcommands)
			forbid("then_glob", a.ThenGlob)
		case sudoArgsAny, sudoArgsNone:
			forbid("subcommands", a.Subcommands)
			forbid("then_glob", a.ThenGlob)
			forbid("values", a.Values)
		}
	}
}

func (r *BotToolPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan BotToolPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// expected_revision null: "I expect no policy yet". An existing policy is a
	// 409, reported as "import it" rather than silently overwritten.
	r.upsert(ctx, req.Config, &plan, nil, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *BotToolPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state BotToolPolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	slug, tool := state.BotSlug.ValueString(), state.Tool.ValueString()
	apiResp, err := r.data.client.ListToolPoliciesV1OrgsOrgIdBotsBotSlugToolPoliciesGetWithResponse(ctx, r.data.orgID, slug)
	if err != nil {
		resp.Diagnostics.AddError("Error reading bot tool policy", err.Error())
		return
	}
	switch apiResp.StatusCode() {
	case http.StatusOK:
	case http.StatusNotFound:
		resp.State.RemoveResource(ctx) // the bot is gone
		return
	default:
		addToolPolicyAPIError(&resp.Diagnostics, "read", slug, tool, apiResp.StatusCode(), apiResp.Body, false)
		return
	}
	if apiResp.JSON200 == nil {
		resp.Diagnostics.AddError("Error reading bot tool policy",
			fmt.Sprintf("Botyard returned HTTP 200 for the tool policies of bot %q without a policy list.", slug))
		return
	}
	policy := findToolPolicy(apiResp.JSON200, tool)
	if policy == nil {
		resp.State.RemoveResource(ctx) // deleted outside Terraform
		return
	}
	unknown := applyPolicyToModel(ctx, policy, &state, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	warnUnmodeledRuleFields(&resp.Diagnostics, slug, tool, unknown)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *BotToolPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state BotToolPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var expected *int64
	if !state.Revision.IsNull() && !state.Revision.IsUnknown() {
		v := state.Revision.ValueInt64()
		expected = &v
	}
	r.upsert(ctx, req.Config, &plan, expected, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *BotToolPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state BotToolPolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	slug, tool := state.BotSlug.ValueString(), state.Tool.ValueString()
	// The API's delete takes no revision: this removes whatever policy is
	// stored now, including a change made after the plan.
	apiResp, err := r.data.client.DeleteToolPoliciesV1OrgsOrgIdBotsBotSlugToolPoliciesDeleteWithResponse(
		ctx, r.data.orgID, slug, client.ToolPolicyDeleteRequest{Tools: []client.PolicedTool{client.PolicedTool(tool)}})
	if err != nil {
		resp.Diagnostics.AddError("Error deleting bot tool policy", err.Error())
		return
	}
	switch apiResp.StatusCode() {
	case http.StatusOK, http.StatusNotFound:
		// Deleted; a missing policy is ignored by the API, and a missing bot has none.
	default:
		addToolPolicyAPIError(&resp.Diagnostics, "delete", slug, tool, apiResp.StatusCode(), apiResp.Body, false)
	}
}

// ImportState imports `<bot_slug>/<tool>`.
func (r *BotToolPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	slug, tool, ok := strings.Cut(req.ID, "/")
	if !ok || slug == "" || !oneOfStr(tool, policedTools...) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Expected `<bot_slug>/<tool>` with tool one of %s, got %q.",
				strings.Join(policedTools, ", "), req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("bot_slug"), slug)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("tool"), tool)...)
}

// upsert saves the plan's policy with the given expected revision and writes
// the stored policy (as Botyard returns it) back into the plan.
//
// It first re-checks the plan's shape with every value known: ValidateConfig
// skips values that are unknown at plan time, so a rule block or matcher
// field that only resolves during apply is checked here, before anything is
// saved.
func (r *BotToolPolicyResource) upsert(ctx context.Context, config tfsdk.Config, plan *BotToolPolicyResourceModel, expected *int64, diags *diag.Diagnostics) {
	useConfiguredAskList(ctx, config, plan, diags)
	if diags.HasError() {
		return
	}
	validateToolPolicyShape(ctx, plan, true, diags)
	if diags.HasError() {
		return
	}
	slug, tool := plan.BotSlug.ValueString(), plan.Tool.ValueString()
	rules := rulesFromModel(ctx, plan, diags)
	if diags.HasError() {
		return
	}
	apiResp, err := r.data.client.UpsertToolPoliciesV1OrgsOrgIdBotsBotSlugToolPoliciesPutWithResponse(
		ctx, r.data.orgID, slug, client.ToolPolicyUpsertRequest{Policies: []client.ToolPolicyUpsert{{
			Enabled:          plan.Enabled.ValueBool(),
			Fallback:         client.ToolPolicyFallback(plan.Fallback.ValueString()),
			Rules:            rules,
			ExpectedRevision: expected,
		}}})
	if err != nil {
		diags.AddError("Error saving bot tool policy", err.Error())
		return
	}
	if apiResp.StatusCode() != http.StatusOK {
		addToolPolicyAPIError(diags, "save", slug, tool, apiResp.StatusCode(), apiResp.Body, expected == nil)
		return
	}
	policy := findToolPolicy(apiResp.JSON200, tool)
	if policy == nil {
		diags.AddError("Bot tool policy missing after save",
			fmt.Sprintf("Botyard accepted the %s policy for bot %q but did not return it.", tool, slug))
		return
	}
	unknown := applyPolicyToModel(ctx, policy, plan, diags)
	warnUnmodeledRuleFields(diags, slug, tool, unknown)
}

// addToolPolicyAPIError turns a refused tool-policy call into a diagnostic
// that says what to do. creating marks a save that expected no policy yet.
func addToolPolicyAPIError(diags *diag.Diagnostics, action, slug, tool string, status int, body []byte, creating bool) {
	var pd client.ProblemDetails
	_ = json.Unmarshal(body, &pd)
	detail := describeAPIError(body)
	switch {
	case status == http.StatusForbidden && pd.ErrorCode == toolPolicyErrorCodeUpgrade:
		diags.AddError("Tool policies are not on this organization's plan",
			fmt.Sprintf("Botyard refused to %s the %s policy of bot %q (HTTP 403: %s).\n\n"+
				"Tool policies need a plan that includes them (Enterprise). Upgrade the organization's plan, or "+
				"remove botyard_bot_tool_policy resources from this configuration.", action, tool, slug, detail))
	case status == http.StatusForbidden && pd.ErrorCode == toolPolicyErrorCodeNotAllowed && action != "read":
		diags.AddError("Not allowed to change this bot's tool policies",
			fmt.Sprintf("Botyard refused to %s the %s policy of bot %q (HTTP 403: %s).\n\n"+
				"Only someone who manages the bot can change its tool policies: its owner, or the API key that "+
				"created it. An API key cannot change bots created in the Botyard app or with another key, even "+
				"if the key's organization role is owner. A bot can never change tool policies.",
				action, tool, slug, detail))
	case status == http.StatusConflict && pd.ErrorCode == toolPolicyErrorCodeStale && creating:
		diags.AddError("Bot tool policy already exists",
			fmt.Sprintf("Bot %q already has a %s policy (HTTP 409: %s).\n\n"+
				"Import it to manage it with Terraform:\n\n  terraform import <resource address> %s/%s",
				slug, tool, detail, slug, tool))
	case status == http.StatusConflict && pd.ErrorCode == toolPolicyErrorCodeStale:
		diags.AddError("Bot tool policy changed outside Terraform",
			fmt.Sprintf("The %s policy of bot %q changed since Terraform last read it (HTTP 409: %s), for "+
				"example through \"Always allow\" on an approval card. Nothing was saved.\n\n"+
				"Run terraform apply again: it refreshes the policy and shows the change, which configuration "+
				"will overwrite unless you add it there.", tool, slug, detail))
	case status == http.StatusNotFound:
		diags.AddError("Bot not found",
			fmt.Sprintf("Botyard has no bot %q that this API key can see (HTTP 404: %s).", slug, detail))
	default:
		diags.AddError("Unexpected response from the tool policies API",
			fmt.Sprintf("Botyard returned HTTP %d to %s the %s policy of bot %q: %s", status, action, tool, slug, detail))
	}
}

func warnUnmodeledRuleFields(diags *diag.Diagnostics, slug, tool string, unknown []string) {
	if len(unknown) == 0 {
		return
	}
	diags.AddWarning("Tool policy has fields this provider does not manage",
		fmt.Sprintf("The %s policy of bot %q has rule fields this provider version does not know: %s. "+
			"The next change to this resource replaces the whole policy without them, which resets them to "+
			"Botyard's defaults. Upgrade the provider to manage them.", tool, slug, strings.Join(unknown, ", ")))
}
