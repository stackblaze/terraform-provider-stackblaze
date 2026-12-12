package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                   = &appResource{}
	_ resource.ResourceWithConfigure      = &appResource{}
	_ resource.ResourceWithImportState    = &appResource{}
	_ resource.ResourceWithValidateConfig = &appResource{}
	_ resource.ResourceWithModifyPlan     = &appResource{}
)

func NewAppResource() resource.Resource { return &appResource{} }

type appResource struct {
	client *Client
}

type appModel struct {
	ID       types.String `tfsdk:"id"`
	Pipeline types.String `tfsdk:"pipeline"`
	Phase    types.String `tfsdk:"phase"`
	Name     types.String `tfsdk:"name"`
	SpecJSON types.String `tfsdk:"spec_json"`

	// Typed add-on blocks (#7), expanded into the spec's `addons` on apply.
	Postgresql []postgresqlModel `tfsdk:"postgresql"`
	Mariadb    []mariadbModel    `tfsdk:"mariadb"`
	Valkey     []valkeyModel     `tfsdk:"valkey"`
	S3         []s3Model         `tfsdk:"s3"`
	Email      []emailModel      `tfsdk:"email"`
}

func (r *appResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_app"
}

func (r *appResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "A StackBlaze app deployed into a project environment (`pipeline` / `phase`). " +
			"Add-ons are declared with the typed blocks (`postgresql`, `mariadb`, `valkey`, `s3`, `email`), which " +
			"expand to the full add-on entry and generate its credentials, or as full entries in `spec_json`'s " +
			"`addons`. They are provisioned with the app and their connection details are injected into its env. " +
			"Removing a typed block, or destroying the app, deletes that add-on and its data.",
		Blocks: addonBlocks(),
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Identifier in the form `pipeline/phase/name`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"pipeline": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Project (pipeline) the app belongs to. Changing this forces a new app.",
				PlanModifiers:       replace,
			},
			"phase": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Environment (phase) of the project. Changing this forces a new app.",
				PlanModifiers:       replace,
			},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "App name (its display name; the API mints the Kubernetes resource name). Changing this forces a new app, and with it new typed add-ons.",
				PlanModifiers:       replace,
			},
			"spec_json": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "App spec encoded as JSON (use Terraform's `jsonencode`). Matches the StackBlaze " +
					"app spec (image, web/worker replicaCount, envVars, addons, ...). An `addons` entry must be complete " +
					"(kind plus `resourceDefinitions`, as `stackblaze export` writes it); short forms such as " +
					"`{ kind = \"postgresql\" }` fail at plan, use the typed blocks instead. `name`, `pipeline` and `phase` " +
					"are taken from the typed attributes and merged in automatically. `stackblaze export` from the CLI " +
					"is the easiest way to obtain a valid spec. Changes made outside Terraform to the fields declared " +
					"here are detected on refresh and shown by `plan` (masked values such as env var values cannot be " +
					"compared); fields not declared here are left to the server.",
			},
		},
	}
}

func (r *appResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("expected *Client, got %T", req.ProviderData))
		return
	}
	r.client = client
}

func (r *appResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan appModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	skip, reattach, d := r.planAddons(&plan)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.apply(ctx, plan, skip, plan.managesAddons()); err != nil {
		resp.Diagnostics.AddError("Creating app", err.Error())
		return
	}
	if err := r.attach(plan, reattach); err != nil {
		resp.Diagnostics.AddError("Attaching add-ons", err.Error())
		return
	}
	plan.ID = types.StringValue(r.id(plan))
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	resp.Diagnostics.Append(r.warnEmailNotLinked(plan)...)
}

func (r *appResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state appModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var out map[string]interface{}
	err := r.client.do("GET", fmt.Sprintf("/api/apps/%s/%s/%s",
		escape(state.Pipeline.ValueString()),
		escape(state.Phase.ValueString()),
		escape(state.Name.ValueString())), nil, &out)
	if IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading app", err.Error())
		return
	}
	// A null/empty body means the CR is gone (the server returns nothing when
	// the phase context cannot be resolved).
	if len(out) == 0 {
		resp.State.RemoveResource(ctx)
		return
	}
	live, _ := out["spec"].(map[string]interface{})
	if live == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	// Reflect drift in the fields the user declared (#8); an import has no
	// spec yet and takes the live one.
	var spec string
	if state.SpecJSON.IsNull() || state.SpecJSON.ValueString() == "" {
		spec, err = importedSpec(live, appIdentityKeys, nil)
	} else {
		spec, err = reconcileSpec(state.SpecJSON.ValueString(), live, appIdentityKeys)
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading app", err.Error())
		return
	}
	state.SpecJSON = types.StringValue(spec)
	state.ID = types.StringValue(r.id(state))
	// A typed add-on no longer attached is dropped, so plan adds it back;
	// its credentials are kept aside for that.
	before := state.credentials()
	state.keepAttachedAddons(liveAddonInstances(live))
	// Merged into what is already kept aside (keep_on_destroy add-ons whose
	// block was removed).
	detached := map[string]map[string]string{}
	if b, d := req.Private.GetKey(ctx, privateDetachedKey); !d.HasError() && len(b) > 0 {
		_ = json.Unmarshal(b, &detached)
	}
	newly := 0
	for n, c := range before {
		if _, still := state.credentials()[n]; !still {
			detached[n] = c
			newly++
		}
	}
	if newly > 0 {
		b, _ := json.Marshal(detached)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateDetachedKey, b)...)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *appResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan appModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var prior appModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	skip, reattach, d := r.planAddons(&plan)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	// An app whose add-ons this resource manages (now or before) always
	// sends its full `addons` list, `[]` when empty: the API reads a missing
	// `addons` as "keep what the app has", so a removed email block would
	// otherwise stay linked (kubero-server #3179).
	if err := r.apply(ctx, plan, skip, plan.managesAddons() || prior.managesAddons()); err != nil {
		resp.Diagnostics.AddError("Updating app", err.Error())
		return
	}
	if err := r.attach(plan, reattach); err != nil {
		resp.Diagnostics.AddError("Re-attaching add-ons", err.Error())
		return
	}
	plan.ID = types.StringValue(r.id(plan))
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)

	removed := removedTypedNames(prior, plan)
	resp.Diagnostics.Append(r.removeTypedAddons(plan, removed, nil, prior.keptNames())...)
	// A kept add-on's credentials stay with the resource (private state), so
	// a block added back later under the same name gets them again.
	resp.Diagnostics.Append(rememberKeptCredentials(ctx, req.Private, resp.Private, prior, removed)...)
	if len(prior.Email) == 0 {
		resp.Diagnostics.Append(r.warnEmailNotLinked(plan)...)
	} else if len(plan.Email) == 0 {
		resp.Diagnostics.Append(r.warnEmailNotUnlinked(plan)...)
	}
}

func (r *appResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state appModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	appPath := fmt.Sprintf("/api/apps/%s/%s/%s",
		escape(state.Pipeline.ValueString()),
		escape(state.Phase.ValueString()),
		escape(state.Name.ValueString()))
	// The typed add-ons' instances, read before the app goes.
	instances := []string{}
	if names := state.typedNames(); len(names) > 0 {
		var out map[string]interface{}
		if err := r.client.do("GET", appPath, nil, &out); err == nil {
			live, _ := out["spec"].(map[string]interface{})
			instances = liveAddonInstances(live)
		}
	}
	err := r.client.doCtx(ctx, "DELETE", appPath, nil, nil)
	if err != nil && !IsNotFound(err) {
		resp.Diagnostics.AddError("Deleting app", err.Error())
		return
	}
	// The server keeps an app's add-ons in the environment after the app is
	// deleted; the typed ones belong to this resource and go with it.
	resp.Diagnostics.Append(r.removeTypedAddons(state, state.typedNames(), instances, state.keptNames())...)
}

func (r *appResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	if len(parts) != 3 {
		resp.Diagnostics.AddError("Invalid import ID", "Expected format \"pipeline/phase/name\".")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("pipeline"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("phase"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), parts[2])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

func (r *appResource) id(m appModel) string {
	return fmt.Sprintf("%s/%s/%s", m.Pipeline.ValueString(), m.Phase.ValueString(), m.Name.ValueString())
}

// apply upserts the app via the idempotent declarative endpoint, merging the
// identity fields into the spec body (the server asserts they match the URL).
//
// sendAddons sends `addons` even when no entry needs sending (`[]`), so the
// API applies removals instead of keeping what the app has.
func (r *appResource) apply(ctx context.Context, plan appModel, skip map[string]string, sendAddons bool) error {
	var spec map[string]interface{}
	if err := json.Unmarshal([]byte(plan.SpecJSON.ValueString()), &spec); err != nil {
		return fmt.Errorf("spec_json is not valid JSON: %w", err)
	}
	spec["name"] = plan.Name.ValueString()
	spec["pipeline"] = plan.Pipeline.ValueString()
	spec["phase"] = plan.Phase.ValueString()
	if typed := plan.expandAddons(skip); len(typed) > 0 || sendAddons {
		existing, _ := spec["addons"].([]interface{})
		spec["addons"] = append(append([]interface{}{}, existing...), typed...)
	}

	return r.client.doCtx(ctx, "POST", fmt.Sprintf("/api/apps/%s/%s/%s/apply?dryRun=false",
		escape(plan.Pipeline.ValueString()),
		escape(plan.Phase.ValueString()),
		escape(plan.Name.ValueString())), spec, nil)
}
