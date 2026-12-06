package provider

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/oapi-codegen/nullable"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// `native_config.host_policy` is the REQUESTED host policy of a self-hosted
// native bot (PlatDev #6341, contract: the generated HostPolicy of #4570).
//
// Why it is writable only on self-hosted bots:
//
//   - On a HOSTED bot the platform owns the machine and the policy. The API
//     heals an inert policy into the full default set, so a declared value
//     would read back as something else (a permanent diff). It stays the
//     read-only `host_policy_json` there, and a declared `host_policy` is a
//     plan-time error.
//   - On a SELF-HOSTED bot the API stores the policy exactly as given, never
//     healed or defaulted, so it round-trips. The runtime gateway can enforce
//     it (PlatDev #6405), but the check ships OFF and is turned on by its own
//     authorized change; until then the request is stored only and the docs
//     must lead with that. Once on, each policy-gated gateway call for a
//     self-hosted Botyard-native runtime is checked against the stored request
//     before it reaches the machine, and a bot with no request is refused every
//     such call. The marker, runtime-busy and runtime-maintenance operations
//     are policy-independent, and a same-machine harness on the local relay is
//     not covered. botyardd still applies only its local BOTYARD_HOST_POLICY
//     (the Helm chart's `hostPolicy`), so the effective policy is
//     requested ∩ local.
//
// Why it is validated at plan time: botyardd decodes a policy with unknown
// fields and members refused, and a refusal is a fatal startup that
// crash-loops the bot (this took the hosted `jack` bot down once, where the
// stored policy is rendered into the pod). Validating here refuses, before
// anything is stored, the mistakes we know the daemon refuses. It is a scoped
// check, not a guarantee the daemon accepts the policy: the daemon checks more
// when it loads one (display syntax, for example), and those checks stay the
// daemon's. The vocabularies (`enabled`, `service_owner`) come from the
// generated client (internal/client/enums.gen.go), never from a list kept here.
// The three rules the schema cannot express but the daemon refuses at startup
// (the `_DAEMON_ONLY` fixtures of proto/testdata/host_policy) are checked in
// validateHostPolicyConfig.
//
// Why it is always written whole: the API replaces host_policy whole
// (REPLACE_WHOLE, "explicit null clears it; omitted means no change"), so the
// provider sends every field, nulls included, and never a partial merge.

const hostingSelfHosted = "self_hosted"

// botHostPolicyModel mirrors client.HostPolicy field for field.
type botHostPolicyModel struct {
	ServiceOwner     types.String         `tfsdk:"service_owner"`
	Enabled          types.Set            `tfsdk:"enabled"`
	Root             types.String         `tfsdk:"root"`
	AllowSudo        types.Bool           `tfsdk:"allow_sudo"`
	SudoExecutables  types.Set            `tfsdk:"sudo_executables"`
	ChildOomScoreAdj types.Int64          `tfsdk:"child_oom_score_adj"`
	Browser          *botHostBrowserModel `tfsdk:"browser"`
}

// botHostBrowserModel mirrors client.HostBrowserPolicy.
type botHostBrowserModel struct {
	Executable       types.String               `tfsdk:"executable"`
	MmapShim         types.String               `tfsdk:"mmap_shim"`
	LibraryPath      types.List                 `tfsdk:"library_path"`
	CacheDir         types.String               `tfsdk:"cache_dir"`
	Display          types.String               `tfsdk:"display"`
	AllowUnsandboxed types.Bool                 `tfsdk:"allow_unsandboxed"`
	Helper           *botHostBrowserHelperModel `tfsdk:"helper"`
	View             *botHostBrowserViewModel   `tfsdk:"view"`
}

// botHostBrowserHelperModel mirrors client.HostBrowserHelperPolicy.
type botHostBrowserHelperModel struct {
	Node   types.String `tfsdk:"node"`
	Script types.String `tfsdk:"script"`
}

// botHostBrowserViewModel mirrors client.HostBrowserViewPolicy.
type botHostBrowserViewModel struct {
	Xvfb       types.String `tfsdk:"xvfb"`
	X11vnc     types.String `tfsdk:"x11vnc"`
	Websockify types.String `tfsdk:"websockify"`
	Novnc      types.String `tfsdk:"novnc"`
	Display    types.String `tfsdk:"display"`
	VncPort    types.Int64  `tfsdk:"vnc_port"`
	WebPort    types.Int64  `tfsdk:"web_port"`
}

func emptyStringSet() types.Set   { return types.SetValueMust(types.StringType, []attr.Value{}) }
func emptyStringList() types.List { return types.ListValueMust(types.StringType, []attr.Value{}) }

func requiredPath(desc string) schema.StringAttribute {
	return schema.StringAttribute{
		Required:            true,
		MarkdownDescription: desc,
		Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
	}
}

// hostPolicySchemaAttribute builds `native_config.host_policy`.
//
// The object is Optional and not Computed: once declared it is authoritative
// and written whole, and removing it (or setting null) clears the stored
// policy. Leaves with an API default (`enabled`, `allow_sudo`,
// `sudo_executables`, `browser.library_path`) are Optional+Computed with that
// default, so a declared policy plans exactly what the API stores. Nullable
// leaves are Optional only: unset is sent as null, which reads back as null.
func hostPolicySchemaAttribute() schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional: true,
		MarkdownDescription: "The host policy this bot **requests** from its self-hosted machine. Only " +
			"valid with `hosting_type = \"self_hosted\"`; on a hosted bot the platform owns the policy and " +
			"declaring this block is a plan-time error (read `host_policy_json` instead).\n\n" +
			"**Stored, and not applied until Botyard enables its requested-policy check.** Until then, the " +
			"platform stores this request exactly as given and returns it, and setting, changing or clearing " +
			"it grants or takes away nothing: the machine's local policy (`BOTYARD_HOST_POLICY`, the Helm " +
			"chart's `hostPolicy` value) alone decides what the runtime performs. Store a policy covering what " +
			"each self-hosted bot needs before the check is on.\n\n" +
			"**Once the check is on**, Botyard's runtime gateway checks each policy-gated host call it sends to " +
			"a self-hosted Botyard-native runtime against this request, before the call reaches the machine, " +
			"and refuses an operation the request does not enable. A bot with no stored `host_policy`, or with " +
			"`enabled` empty, is then refused every such call. The request only narrows: a call it admits " +
			"still needs the machine's local policy to allow it. A change applies on the bot's next host call. " +
			"Four operations on the runtime's own state never consult either policy: setting and clearing " +
			"the important marker, the runtime busy query, and the runtime maintenance control. The check does not " +
			"cover a harness on the same machine that calls the runtime through its local relay; only the " +
			"local policy applies there, so removing this block is not a revocation on that path. `root`, " +
			"`child_oom_score_adj` and the browser's paths are stored but not compared: the machine's local " +
			"policy decides them. A call Botyard refuses never reaches the machine, so the runtime's host-tool " +
			"audit log has no line for it.\n\n" +
			"The block is written whole on every change, never merged: a field left out is sent as its " +
			"default or null. Removing the block, or setting `host_policy = null`, clears the stored policy. " +
			"Removing the whole `native_config` block leaves it in place. A policy read by `terraform import` " +
			"is not Terraform's to clear until Terraform has written one: left undeclared, it stays on the " +
			"bot (with a plan warning).\n\n" +
			"At plan time the provider checks values against the API's schema (the `enabled` and " +
			"`service_owner` vocabularies, ranges, required fields) and three rules of the daemon's policy " +
			"format: a `browser` requires `service_owner = \"native\"`, every browser, helper and view path " +
			"must be absolute, and `browser.display` must match the view's display. The daemon checks more " +
			"when it loads a policy (for example the syntax of a display name), so passing these checks does " +
			"not guarantee the daemon accepts it.",
		Attributes: map[string]schema.Attribute{
			"service_owner": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Native service ownership: `native` (one daemon owns a separate native " +
					"service namespace) or `disabled` (no turn capability, no host services). Unset means " +
					"`disabled`.",
				Validators: []validator.String{stringvalidator.OneOf(client.HostPolicyServiceOwnerValues...)},
			},
			"enabled": schema.SetAttribute{
				ElementType: types.StringType,
				Optional:    true,
				Computed:    true,
				Default:     setdefault.StaticValue(emptyStringSet()),
				MarkdownDescription: "The daemon tools this bot requests, by policy variant: " +
					"`" + strings.Join(client.HostPolicyEnabledValues, "`, `") + "`. Empty (the default) " +
					"means none, not all.",
				Validators: []validator.Set{
					setvalidator.ValueStringsAre(stringvalidator.OneOf(client.HostPolicyEnabledValues...)),
				},
			},
			"root": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "The file API root, an absolute path on the bot's machine. Botyard stores " +
					"it but does not compare it: the file root the bot gets is the one in the machine's local policy.",
			},
			"allow_sudo": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				MarkdownDescription: "Request elevation through `sudo_exec`. Defaults to `false`.",
			},
			"sudo_executables": schema.SetAttribute{
				ElementType: types.StringType,
				Optional:    true,
				Computed:    true,
				Default:     setdefault.StaticValue(emptyStringSet()),
				MarkdownDescription: "Absolute executables allowed through sudo. Empty (the default) means " +
					"unrestricted: granting `sudo_exec` is the decision, and this list only restricts below it. " +
					"Once Botyard enables its requested-policy check, a non-empty list admits only a command given " +
					"as an absolute path on it, since Botyard cannot resolve a bare name against the machine's " +
					"`PATH`. The machine's own list is checked separately; the two are never merged.",
			},
			"child_oom_score_adj": schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "Linux OOM victim preference for every command the daemon spawns, from 1 " +
					"to 1000. Unset means 500. Ignored off Linux.",
				Validators: []validator.Int64{int64validator.Between(1, 1000)},
			},
			"browser": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "The daemon-owned browser. Unset means no browser. Requires " +
					"`service_owner = \"native\"`. Every path must be absolute.",
				Attributes: map[string]schema.Attribute{
					"executable": requiredPath("The Chrome executable."),
					"mmap_shim": schema.StringAttribute{
						Optional:            true,
						MarkdownDescription: "The mmap shim loaded through `LD_PRELOAD`; unset means no preload.",
					},
					"library_path": schema.ListAttribute{
						ElementType: types.StringType,
						Optional:    true,
						Computed:    true,
						Default:     listdefault.StaticValue(emptyStringList()),
						MarkdownDescription: "Directories prepended through `LD_LIBRARY_PATH`, in order, at most " +
							"eight. Defaults to none.",
						Validators: []validator.List{listvalidator.SizeAtMost(8)},
					},
					"cache_dir": schema.StringAttribute{
						Optional: true,
						MarkdownDescription: "Chrome's disk cache directory, on block-backed storage. Unset means " +
							"`/var/cache/botyard-browser`.",
					},
					"display": schema.StringAttribute{
						Optional: true,
						MarkdownDescription: "The X display (`:N` or `:N.S`) for a headed browser; unset means " +
							"headless. With `view` set it must be unset or equal the view's display.",
					},
					"allow_unsandboxed": schema.BoolAttribute{
						Optional: true,
						MarkdownDescription: "Permit `--no-sandbox` when the sandbox is unavailable. Unset means " +
							"`false`: the browser then refuses to launch.",
					},
					"helper": schema.SingleNestedAttribute{
						Optional: true,
						MarkdownDescription: "The Playwright helper behind the agent-facing browser tool. Unset " +
							"means the browser runs but the tool refuses.",
						Attributes: map[string]schema.Attribute{
							"node":   requiredPath("The Node executable."),
							"script": requiredPath("The helper's entry script."),
						},
					},
					"view": schema.SingleNestedAttribute{
						Optional:            true,
						MarkdownDescription: "The human view (Xvfb, VNC and noVNC); unset means none.",
						Attributes: map[string]schema.Attribute{
							"xvfb":       requiredPath("The Xvfb executable."),
							"x11vnc":     requiredPath("The x11vnc executable."),
							"websockify": requiredPath("The websockify executable."),
							"novnc":      requiredPath("The noVNC static client directory."),
							"display": schema.StringAttribute{
								Optional:            true,
								MarkdownDescription: "The X display (`:N`) the view and the browser run on. Unset means `:99`.",
							},
							"vnc_port": schema.Int64Attribute{
								Optional:            true,
								MarkdownDescription: "x11vnc's loopback port, 1024 to 65535. Unset means 5900.",
								Validators:          []validator.Int64{int64validator.Between(1024, 65535)},
							},
							"web_port": schema.Int64Attribute{
								Optional:            true,
								MarkdownDescription: "websockify's loopback port, 1024 to 65535. Unset means 6080.",
								Validators:          []validator.Int64{int64validator.Between(1024, 65535)},
							},
						},
					},
				},
			},
		},
	}
}

// --- Plan-time validation ---------------------------------------------------

// hostPolicyPath is the attribute path of the block.
var hostPolicyPath = path.Root("native_config").AtName("host_policy")

func declaredHostPolicy(m BotResourceModel) *botHostPolicyModel {
	if m.NativeConfig == nil {
		return nil
	}
	return m.NativeConfig.HostPolicy
}

// validateHostPolicyHosting refuses a declared host_policy on a bot that is
// not self-hosted. An unknown hosting_type is left for the apply-time plan,
// where it is known.
func validateHostPolicyHosting(m BotResourceModel, diags *diag.Diagnostics) {
	if declaredHostPolicy(m) == nil || m.HostingType.IsNull() || m.HostingType.IsUnknown() {
		return
	}
	if m.HostingType.ValueString() != hostingSelfHosted {
		diags.AddAttributeError(hostPolicyPath, "host_policy requires a self-hosted bot",
			"`native_config.host_policy` can only be set on a bot with hosting_type = \"self_hosted\". "+
				"This bot's hosting_type is \""+m.HostingType.ValueString()+"\": the platform owns a hosted bot's "+
				"host policy. Remove the block, and read the policy from `native_config.host_policy_json`.")
	}
}

// validateHostPolicyConfig checks the rules the API schema cannot express but
// botyardd refuses at startup: proto/testdata/host_policy's `_DAEMON_ONLY`
// fixtures (browser_without_native, browser_relative_executable,
// view_display_mismatch). Unknown values are skipped.
func validateHostPolicyConfig(hp *botHostPolicyModel, diags *diag.Diagnostics) {
	if hp == nil || hp.Browser == nil {
		return
	}
	b := hp.Browser
	bp := hostPolicyPath.AtName("browser")
	if !hp.ServiceOwner.IsUnknown() && hp.ServiceOwner.ValueString() != string(client.SparseHostPolicyServiceOwnerNative) {
		diags.AddAttributeError(hostPolicyPath.AtName("service_owner"), "browser requires service_owner = \"native\"",
			"The browser is a daemon-supervised service, and the daemon does not accept a policy with a browser "+
				"under any other service_owner. Set service_owner = \"native\" or remove `browser`.")
	}
	requireAbsolute(bp.AtName("executable"), b.Executable, diags)
	requireAbsolute(bp.AtName("mmap_shim"), b.MmapShim, diags)
	requireAbsolute(bp.AtName("cache_dir"), b.CacheDir, diags)
	if !b.LibraryPath.IsNull() && !b.LibraryPath.IsUnknown() {
		for i, e := range b.LibraryPath.Elements() {
			if s, ok := e.(types.String); ok {
				requireAbsolute(bp.AtName("library_path").AtListIndex(i), s, diags)
			}
		}
	}
	if h := b.Helper; h != nil {
		requireAbsolute(bp.AtName("helper").AtName("node"), h.Node, diags)
		requireAbsolute(bp.AtName("helper").AtName("script"), h.Script, diags)
	}
	if v := b.View; v != nil {
		vp := bp.AtName("view")
		requireAbsolute(vp.AtName("xvfb"), v.Xvfb, diags)
		requireAbsolute(vp.AtName("x11vnc"), v.X11vnc, diags)
		requireAbsolute(vp.AtName("websockify"), v.Websockify, diags)
		requireAbsolute(vp.AtName("novnc"), v.Novnc, diags)
		viewDisplay := ":99" // the daemon's default view display
		if !v.Display.IsNull() {
			viewDisplay = v.Display.ValueString()
		}
		if !b.Display.IsNull() && !b.Display.IsUnknown() && !v.Display.IsUnknown() && b.Display.ValueString() != viewDisplay {
			diags.AddAttributeError(bp.AtName("display"), "browser.display must match the view's display",
				"With `view` set the browser runs on the view's display ("+viewDisplay+"), and the daemon does not "+
					"accept a policy whose browser.display names another. Leave browser.display unset or set it to "+viewDisplay+".")
		}
	}
}

func requireAbsolute(p path.Path, v types.String, diags *diag.Diagnostics) {
	if v.IsNull() || v.IsUnknown() || strings.HasPrefix(v.ValueString(), "/") {
		return
	}
	diags.AddAttributeError(p, "Path must be absolute",
		"The daemon does not accept a relative browser path; \""+v.ValueString()+"\" is not absolute.")
}

// warnHostPolicyLeftInPlace explains a plan that stops tracking a stored
// policy without clearing it. Two plans do that: dropping the whole
// native_config block, and (observed) not declaring a policy that was only
// read on import, which Terraform never wrote and so does not clear.
func warnHostPolicyLeftInPlace(plan BotResourceModel, state *BotResourceModel, observed bool, diags *diag.Diagnostics) {
	if state == nil || declaredHostPolicy(*state) == nil || declaredHostPolicy(plan) != nil {
		return
	}
	if observed {
		diags.AddAttributeWarning(path.Root("native_config"), "host_policy is left in place",
			"The bot's host policy was read on import and has never been written by Terraform. With no "+
				"`host_policy` declared, Terraform stops tracking it but leaves it on the bot. To clear it with "+
				"Terraform, declare a policy and apply it first; removing it after that clears it.")
		return
	}
	if plan.NativeConfig != nil {
		return // removing host_policy alone clears it
	}
	diags.AddAttributeWarning(path.Root("native_config"), "host_policy is left in place",
		"Removing the `native_config` block stops managing the bot's host policy but does not clear it: the "+
			"last applied policy stays on the bot. To clear it, keep `native_config` and remove `host_policy` "+
			"(or set it to null) and apply that first.")
}

// hostPolicyObservedKey marks a policy that is in state only because import
// read it. Observing a policy is not owning it: until Terraform writes a
// declared policy, an undeclared one is left alone rather than cleared.
// A matching declaration plans no change, so ownership passes on the first
// write that carries the policy, not at import.
const hostPolicyObservedKey = "host_policy_observed"

func hostPolicyObserved(ctx context.Context, p privateGetter, diags *diag.Diagnostics) bool {
	if p == nil {
		return false
	}
	raw, d := p.GetKey(ctx, hostPolicyObservedKey)
	diags.Append(d...)
	return string(raw) == "true"
}

func setHostPolicyObserved(ctx context.Context, p privateSetter, observed bool, diags *diag.Diagnostics) {
	if p == nil {
		return
	}
	var v []byte // nil removes the key
	if observed {
		v = []byte("true")
	}
	diags.Append(p.SetKey(ctx, hostPolicyObservedKey, v)...)
}

// ownedPrior is the prior native_config as far as Terraform owns it: an
// observed, never-written policy is dropped, so leaving it undeclared omits
// host_policy from the write instead of clearing it.
func ownedPrior(prior *botNativeConfigModel, observed bool) *botNativeConfigModel {
	if prior == nil || !observed {
		return prior
	}
	owned := *prior
	owned.HostPolicy = nil
	return &owned
}

func hostPolicyWire(hp *botHostPolicyModel) client.HostPolicy {
	var w client.HostPolicy
	setNullableString(&w.ServiceOwner, hp.ServiceOwner)
	enabled := make([]client.HostPolicyEnabled, 0)
	for _, s := range setStrings(hp.Enabled) {
		enabled = append(enabled, client.HostPolicyEnabled(s))
	}
	w.Enabled = &enabled
	setNullableString(&w.Root, hp.Root)
	allowSudo := hp.AllowSudo.ValueBool()
	w.AllowSudo = &allowSudo
	sudo := setStrings(hp.SudoExecutables)
	w.SudoExecutables = &sudo
	setNullableInt(&w.ChildOomScoreAdj, hp.ChildOomScoreAdj)
	if b := hp.Browser; b != nil {
		wb := client.HostBrowserPolicy{Executable: b.Executable.ValueString()}
		setNullableString(&wb.MmapShim, b.MmapShim)
		lib := listStrings(b.LibraryPath)
		wb.LibraryPath = &lib
		setNullableString(&wb.CacheDir, b.CacheDir)
		setNullableString(&wb.Display, b.Display)
		if !b.AllowUnsandboxed.IsNull() && !b.AllowUnsandboxed.IsUnknown() {
			wb.AllowUnsandboxed.Set(b.AllowUnsandboxed.ValueBool())
		}
		if h := b.Helper; h != nil {
			wb.Helper.Set(client.HostBrowserHelperPolicy{Node: h.Node.ValueString(), Script: h.Script.ValueString()})
		}
		if v := b.View; v != nil {
			wv := client.HostBrowserViewPolicy{
				Xvfb: v.Xvfb.ValueString(), X11vnc: v.X11vnc.ValueString(),
				Websockify: v.Websockify.ValueString(), Novnc: v.Novnc.ValueString(),
			}
			setNullableString(&wv.Display, v.Display)
			setNullableInt(&wv.VncPort, v.VncPort)
			setNullableInt(&wv.WebPort, v.WebPort)
			wb.View.Set(wv)
		}
		w.Browser.Set(wb)
	}
	return w
}

// hostPolicyPatchValue is the `host_policy` value of a NativeConfigPatch, and
// whether to send it at all. A declared policy is sent whole. An undeclared
// one is sent as null only when it was managed before (prior state), which is
// how removing it clears it; a policy Terraform never managed is not touched.
func hostPolicyPatchValue(declared, prior *botHostPolicyModel) (nullable.Nullable[client.HostPolicy], bool) {
	var v nullable.Nullable[client.HostPolicy]
	switch {
	case declared != nil:
		v.Set(hostPolicyWire(declared))
	case prior != nil:
		v.SetNull()
	default:
		return v, false
	}
	return v, true
}

// mapHostPolicy reads the API's HostPolicy into the model. Absent is nil.
// Defaults the API may leave out are filled in, so a declared default never
// reads back as a diff.
func mapHostPolicy(hp *client.HostPolicy) *botHostPolicyModel {
	if hp == nil {
		return nil
	}
	m := &botHostPolicyModel{
		ServiceOwner:     nullableToString(hp.ServiceOwner),
		Root:             nullableToString(hp.Root),
		AllowSudo:        types.BoolValue(hp.AllowSudo != nil && *hp.AllowSudo),
		ChildOomScoreAdj: nullableToInt64(hp.ChildOomScoreAdj),
		Enabled:          emptyStringSet(),
		SudoExecutables:  emptyStringSet(),
	}
	if hp.Enabled != nil {
		ss := make([]string, 0, len(*hp.Enabled))
		for _, e := range *hp.Enabled {
			ss = append(ss, string(e))
		}
		m.Enabled = stringsToSet(ss)
	}
	if hp.SudoExecutables != nil {
		m.SudoExecutables = stringsToSet(*hp.SudoExecutables)
	}
	if b, ok := nullableValue(hp.Browser); ok {
		mb := &botHostBrowserModel{
			Executable:       types.StringValue(b.Executable),
			MmapShim:         nullableToString(b.MmapShim),
			LibraryPath:      emptyStringList(),
			CacheDir:         nullableToString(b.CacheDir),
			Display:          nullableToString(b.Display),
			AllowUnsandboxed: types.BoolNull(),
		}
		if v, ok := nullableValue(b.AllowUnsandboxed); ok {
			mb.AllowUnsandboxed = types.BoolValue(v)
		}
		if b.LibraryPath != nil {
			vals := make([]attr.Value, 0, len(*b.LibraryPath))
			for _, s := range *b.LibraryPath {
				vals = append(vals, types.StringValue(s))
			}
			mb.LibraryPath = types.ListValueMust(types.StringType, vals)
		}
		if h, ok := nullableValue(b.Helper); ok {
			mb.Helper = &botHostBrowserHelperModel{Node: types.StringValue(h.Node), Script: types.StringValue(h.Script)}
		}
		if v, ok := nullableValue(b.View); ok {
			mb.View = &botHostBrowserViewModel{
				Xvfb: types.StringValue(v.Xvfb), X11vnc: types.StringValue(v.X11vnc),
				Websockify: types.StringValue(v.Websockify), Novnc: types.StringValue(v.Novnc),
				Display: nullableToString(v.Display),
				VncPort: nullableToInt64(v.VncPort),
				WebPort: nullableToInt64(v.WebPort),
			}
		}
		m.Browser = mb
	}
	return m
}

// adoptImportedHostPolicy makes an import of a self-hosted native bot carry
// its stored host policy, so a configuration that declares the same policy
// plans no change. Hosted bots, and bots without a policy, import as before.
// It reports whether it adopted one: the caller records that as observed,
// not owned (hostPolicyObservedKey).
func adoptImportedHostPolicy(b *client.Bot, state *BotResourceModel) bool {
	if b.Harness != client.BotHarnessBotyardNative || string(b.HostingType) != hostingSelfHosted ||
		state.Config != nil || state.NativeConfig != nil {
		return false
	}
	nc, err := b.NativeDesiredConfig()
	if err != nil || nc.HostPolicy == nil {
		return false // an unreadable config is reported by mapBotDesiredConfig's own read
	}
	state.NativeConfig = &botNativeConfigModel{HostPolicy: mapHostPolicy(nc.HostPolicy)}
	return true
}

// hostPolicyJSON renders the policy for the read-only `host_policy_json`.
// An absent policy is null rather than "null" or "{}".
func hostPolicyJSON(hp *client.HostPolicy) types.String {
	if hp == nil {
		return types.StringNull()
	}
	b, err := json.Marshal(hp)
	if err != nil {
		return types.StringNull()
	}
	return types.StringValue(string(b))
}

// --- small helpers ------------------------------------------------------------

func setNullableString[T ~string](dst *nullable.Nullable[T], v types.String) {
	if v.IsNull() || v.IsUnknown() {
		dst.SetNull()
		return
	}
	dst.Set(T(v.ValueString()))
}

func setNullableInt(dst *nullable.Nullable[int], v types.Int64) {
	if v.IsNull() || v.IsUnknown() {
		dst.SetNull()
		return
	}
	dst.Set(int(v.ValueInt64()))
}

func nullableValue[T any](n nullable.Nullable[T]) (T, bool) {
	var zero T
	if !n.IsSpecified() || n.IsNull() {
		return zero, false
	}
	v, err := n.Get()
	if err != nil {
		return zero, false
	}
	return v, true
}

func nullableToString[T ~string](n nullable.Nullable[T]) types.String {
	if v, ok := nullableValue(n); ok {
		return types.StringValue(string(v))
	}
	return types.StringNull()
}

func nullableToInt64(n nullable.Nullable[int]) types.Int64 {
	if v, ok := nullableValue(n); ok {
		return types.Int64Value(int64(v))
	}
	return types.Int64Null()
}

func setStrings(s types.Set) []string {
	out := make([]string, 0)
	if s.IsNull() || s.IsUnknown() {
		return out
	}
	_ = s.ElementsAs(context.Background(), &out, false)
	return out
}

func listStrings(l types.List) []string {
	out := make([]string, 0)
	if l.IsNull() || l.IsUnknown() {
		return out
	}
	_ = l.ElementsAs(context.Background(), &out, false)
	return out
}

// stringsToSet drops repeats: the API tolerates them ("the daemon reads a
// set"), and a Terraform set cannot hold them.
func stringsToSet(ss []string) types.Set {
	vals := make([]attr.Value, 0, len(ss))
	seen := make(map[string]bool, len(ss))
	for _, s := range ss {
		if seen[s] {
			continue
		}
		seen[s] = true
		vals = append(vals, types.StringValue(s))
	}
	return types.SetValueMust(types.StringType, vals)
}
