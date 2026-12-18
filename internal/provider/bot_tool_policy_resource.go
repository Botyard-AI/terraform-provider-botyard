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
	"github.com/Botyard-AI/terraform-provider-botyard/internal/policyview"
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
// with 409 instead of being silently overwritten. Deletes check the planned revision too.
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
	resp.Schema = schema.Schema{Version: 1,
		MarkdownDescription: "Manages a bot's **tool policy** for one tool: which calls of `send_email`, `sudo_exec` " +
			"or `process_start` the bot may make, and what a call no rule allows gets (`fallback`). A policy limits " +
			"a tool the bot has; it never grants one. Requires a plan with tool policies (Enterprise).\n\n" +
			"Use one resource per bot and tool, and set either `document` or the legacy block that matches `tool`. Omit the ask list to read it without managing it; set it to `[]` to clear it. Terraform manages the rest of the policy. Destroy or replacement deletes **all** rules, including omitted ask lists.\n\n" +
			"Explicit prohibitions take precedence, then ask rules, allow rules and finally the fallback. With `fallback = \"allow\"`, unmatched calls pass: ask rules are not a security boundary.\n\n" +
			"**Changes made outside Terraform.** Choosing *Always allow* on an approval card adds a rule to the " +
			"stored policy. The next plan shows it as drift and would remove it: add the rule to configuration to " +
			"keep it. If the policy changes between plan and apply, creating or updating the resource fails with a " +
			"conflict instead of overwriting the change; run `terraform apply` again to plan against the new " +
			"version. Destroy and identity replacement check the planned revision and remove the entire policy, including unmanaged asks.\n\n" +
			"**Permissions.** The caller needs permission to update the bot and manage its policies. A bot cannot write its own policies.\n\n" +
			"`status` is deprecated and null after refresh. See the [v2 upgrade guide](../guides/upgrading-to-v2).",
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
			"document":      policyDocumentSchema(true),
			"revision":      schema.Int64Attribute{Computed: true, MarkdownDescription: "Last stored revision, checked on update and deletion."},
			"status":        schema.StringAttribute{Computed: true, DeprecationMessage: policyDeprecation, MarkdownDescription: policyDeprecation},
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
	if unresolved(path.Root("document"), m.Document) {
		return
	}
	if !m.Document.IsNull() {
		validateConfiguredDocument(ctx, m.Document, tool, diags)
		for name, obj := range blocks {
			if !unresolved(path.Root(name), obj) && !obj.IsNull() {
				diags.AddError("Conflicting policy views", "Set document or one legacy tool block, not both.")
			}
		}
		return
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
	snapshot := state.key().read(ctx, r.data, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if snapshot.row == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	state.refresh(ctx, snapshot.row, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	}
}

func (m BotToolPolicyResourceModel) key() policyKey {
	return policyKey{slug: m.BotSlug.ValueString(), tool: m.Tool.ValueString()}
}
func (m *BotToolPolicyResourceModel) refresh(ctx context.Context, row *policyRow, d *diag.Diagnostics) {
	raw, err := row.Document.legacyView()
	if m.Document.IsNull() && err == nil {
		prior := m.SudoExec
		var p policyview.ToolPolicyResponse
		p.Enabled = *row.Enabled
		p.Fallback = policyview.ToolPolicyFallback(row.Fallback)
		p.Revision = row.Revision
		p.Tool = policyview.PolicedTool(m.Tool.ValueString())
		if json.Unmarshal(raw, &p.Rules) != nil || len(applyPolicyToModel(ctx, &p, m, d)) != 0 {
			invalidPolicyResponse(d)
			return
		}
		if row.Document.Tool == toolPolicySudoExec && !prior.IsNull() && !prior.IsUnknown() {
			// The engine merges forbidden flags by program. Keep an equivalent
			// per-command split in HCL, but never substitute the prior ask rules.
			attrs := m.SudoExec.Attributes()
			attrs["commands"] = prior.Attributes()["commands"]
			candidate := *m
			var probe diag.Diagnostics
			candidate.SudoExec, probe = types.ObjectValue(sudoExecAttrTypes(), attrs)
			rules := rulesFromModel(ctx, &candidate, &probe)
			if doc, err := fromPolicyView(policyToken(rules)); !probe.HasError() && err == nil && doc.equivalent(row.Document) {
				m.SudoExec = candidate.SudoExec
			}
		}
		return
	}
	m.Document, err = row.Document.object(ctx, m.Document)
	if err != nil {
		d.AddError("Cannot decode typed policy", err.Error())
		return
	}
	m.SendEmail = types.ObjectNull(sendEmailAttrTypes())
	m.SudoExec = types.ObjectNull(sudoExecAttrTypes())
	m.ProcessStart = types.ObjectNull(processStartAttrTypes())
	m.ID = types.StringValue(m.BotSlug.ValueString() + "/" + m.Tool.ValueString())
	m.Revision = types.Int64Value(row.Revision)
	m.Status = types.StringNull()
	m.Fallback = types.StringValue(row.Fallback)
	m.Enabled = types.BoolValue(*row.Enabled)
}

func (r *BotToolPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state BotToolPolicyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if state.Revision.ValueInt64() <= 0 {
		resp.Diagnostics.AddError("Missing policy revision", "Refresh before updating the policy.")
		return
	}
	expected := state.Revision.ValueInt64Pointer()
	r.upsert(ctx, req.Config, &plan, expected, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *BotToolPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state BotToolPolicyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if !resp.Diagnostics.HasError() {
		state.key().remove(ctx, r.data, state.Revision.ValueInt64(), &resp.Diagnostics)
	}
}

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
	intent := policyIntent{Enabled: plan.Enabled.ValueBool(), Fallback: plan.Fallback.ValueString(), Expected: expected, Legacy: plan.Document.IsNull()}
	var err error
	if intent.Legacy {
		rules := rulesFromModel(ctx, plan, diags)
		if diags.HasError() {
			return
		}
		intent.Document, err = fromPolicyView(policyToken(rules))
		switch plan.Tool.ValueString() {
		case toolPolicySendEmail:
			intent.KeepAsk = plan.SendEmail.Attributes()["ask_rules"].IsNull()
		case toolPolicySudoExec:
			intent.KeepAsk = plan.SudoExec.Attributes()["ask_commands"].IsNull()
		case toolPolicyProcessStart:
			intent.KeepAsk = plan.ProcessStart.Attributes()["ask_programs"].IsNull()
		}
	} else {
		intent.Document, err = configuredDocument(plan.Document, plan.Tool.ValueString())
	}
	if err != nil {
		diags.AddError("Invalid policy document", err.Error())
		return
	}
	row := plan.key().save(ctx, r.data, intent, diags)
	if !diags.HasError() {
		plan.refresh(ctx, row, diags)
	}
}

// addToolPolicyAPIError turns a refused tool-policy call into a diagnostic
// that says what to do. creating marks a save that expected no policy yet.
func addToolPolicyAPIError(diags *diag.Diagnostics, action, slug, tool string, status int, body []byte, creating bool) {
	var pd client.ProblemDetails
	_ = json.Unmarshal(body, &pd)
	detail := "request refused"
	key := slug + "/" + tool
	switch {
	case status == 422 && pd.ErrorCode == "tool_policy_needs_newer_editor":
		diags.AddError("Full policy document required", key+": Botyard refused this change because it would discard policy data. Upgrade to a v2-capable provider, refresh, describe the full policy in document, then plan again. Do not destroy and recreate.")
	case status == 422 && pd.ErrorCode == "tool_policy_document_not_yet_accepted":
		diags.AddError("Policy content not yet accepted", key+": This API still requires legacy-representable policies. Nothing was saved.")
	case status == 422:
		diags.AddError("Invalid tool policy", key+": Botyard refused the policy (HTTP 422). Check the document and tool schema.")
	case status == 409 && pd.ErrorCode == "tool_policy_unreadable":
		diags.AddError("Unreadable policy", key+": Upgrade the API and provider before editing. Keep the existing state.")
	case status == 409 && pd.ErrorCode == toolPolicyErrorCodeStale && !creating && strings.Contains(tool, "/"):
		diags.AddError("MCP policy changed outside Terraform", key+": Refresh and review the plan before retrying.")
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
				"if the key's organization role is owner. A bot cannot write its own policies.",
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
			fmt.Sprintf("Check that the API supports provider v2 and the key can see bot %q (HTTP 404: %s). State was not removed.", slug, detail))
	default:
		diags.AddError("Unexpected response from the tool policies API",
			fmt.Sprintf("Botyard returned HTTP %d to %s the %s policy of bot %q: %s", status, action, tool, slug, detail))
	}
}
