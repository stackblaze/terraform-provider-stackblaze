package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                = &pipelineResource{}
	_ resource.ResourceWithConfigure   = &pipelineResource{}
	_ resource.ResourceWithImportState = &pipelineResource{}
)

func NewPipelineResource() resource.Resource { return &pipelineResource{} }

type pipelineResource struct {
	client *Client
}

type pipelineModel struct {
	ID       types.String `tfsdk:"id"`
	Name     types.String `tfsdk:"name"`
	SpecJSON types.String `tfsdk:"spec_json"`
	// ConfirmPhaseDelete is request-only: it adds ?confirmPhaseDelete=true to
	// the apply call and is never part of the pipeline spec.
	ConfirmPhaseDelete types.Bool `tfsdk:"confirm_phase_delete"`
}

func (r *pipelineResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_pipeline"
}

func (r *pipelineResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A StackBlaze project (the API calls it a pipeline) and its environments (phases). " +
			"Creating a project with Terraform switches Infrastructure as Code on for it.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Pipeline identifier (equal to `name`).",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Project (pipeline) name. Changing this forces a new project.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"spec_json": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Pipeline spec encoded as JSON (use Terraform's `jsonencode`). " +
					"Matches the StackBlaze pipeline spec (phases, deploymentstrategy, buildpack, git, ...). " +
					"`stackblaze export` from the CLI is the easiest way to obtain a valid spec. Changes made outside " +
					"Terraform to the fields declared here are detected on refresh and shown by `plan`; fields not " +
					"declared here are left to the server.",
			},
			"confirm_phase_delete": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "Allow an update that removes or disables an environment (phase) whose namespace " +
					"on a dedicated cluster still holds workloads. Deleting or disabling such an environment deletes " +
					"its namespace and everything in it (apps, pods, volumes and their data). Without this, the API " +
					"refuses the update and nothing is changed. Moving an environment to another cluster is always " +
					"refused while its namespace has workloads, whatever this is set to. Not sent as part of the spec. " +
					"Defaults to `false`.",
			},
		},
	}
}

func (r *pipelineResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *pipelineResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan pipelineModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.apply(ctx, plan); err != nil {
		resp.Diagnostics.Append(applyErrorDiagnostics("Creating pipeline", err)...)
		return
	}
	plan.ID = plan.Name
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *pipelineResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state pipelineModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	live, err := r.live(state)
	if IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading pipeline", err.Error())
		return
	}
	// Reflect drift in the fields the user declared (#8); an import has no
	// spec yet and takes the live one.
	var spec string
	if state.SpecJSON.IsNull() || state.SpecJSON.ValueString() == "" {
		spec, err = importedSpec(pipelineLiveForImport(live), pipelineIdentityKeys, pipelineImportDrop)
	} else {
		spec, err = reconcileSpec(state.SpecJSON.ValueString(), live, pipelineIdentityKeys)
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading pipeline", err.Error())
		return
	}
	state.SpecJSON = types.StringValue(spec)
	state.ID = state.Name
	if state.ConfirmPhaseDelete.IsNull() || state.ConfirmPhaseDelete.IsUnknown() {
		// Imported resources have no value yet; match the schema default.
		state.ConfirmPhaseDelete = types.BoolValue(false)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *pipelineResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan pipelineModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.apply(ctx, plan); err != nil {
		resp.Diagnostics.Append(applyErrorDiagnostics("Updating pipeline", err)...)
		return
	}
	plan.ID = plan.Name
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *pipelineResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state pipelineModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.doCtx(ctx, "DELETE", "/api/pipelines/"+escape(state.Name.ValueString()), nil, nil)
	if err != nil && !IsNotFound(err) {
		resp.Diagnostics.AddError("Deleting pipeline", err.Error())
	}
}

func (r *pipelineResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("name"), req, resp)
}

// live returns the pipeline's live spec, or a 404 apiError when it is gone.
//
// It prefers the apply dry-run's `current`: the spec as `export` writes it
// (shared add-on specs applied, credentials redacted, kubero-server#2718).
// The dry-run needs IaC on and pipeline:write; when it is refused (IaC
// switched off since, read-only token) the plain GET is used instead.
func (r *pipelineResource) live(state pipelineModel) (map[string]interface{}, error) {
	name := state.Name.ValueString()
	body := map[string]interface{}{}
	if s := state.SpecJSON.ValueString(); s != "" {
		_ = json.Unmarshal([]byte(s), &body)
	}
	var dry struct {
		Exists  bool                   `json:"exists"`
		Current map[string]interface{} `json:"current"`
	}
	err := r.client.do("POST", "/api/pipelines/"+escape(name)+"/apply?dryRun=true", body, &dry)
	if err == nil {
		if !dry.Exists || dry.Current == nil {
			return nil, &apiError{Status: 404, Body: "pipeline not found"}
		}
		return dry.Current, nil
	}
	var out map[string]interface{}
	if err := r.client.do("GET", "/api/pipelines/"+escape(name), nil, &out); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, &apiError{Status: 404, Body: "pipeline not found"}
	}
	return out, nil
}

// apply upserts the pipeline via the idempotent declarative endpoint.
func (r *pipelineResource) apply(ctx context.Context, plan pipelineModel) error {
	var spec map[string]interface{}
	if err := json.Unmarshal([]byte(plan.SpecJSON.ValueString()), &spec); err != nil {
		return fmt.Errorf("spec_json is not valid JSON: %w", err)
	}
	p := "/api/pipelines/" + escape(plan.Name.ValueString()) + "/apply?dryRun=false"
	if plan.ConfirmPhaseDelete.ValueBool() {
		p += "&confirmPhaseDelete=true"
	}
	err := r.client.doCtx(ctx, "POST", p, spec, nil)
	if pe := asPhaseNamespaceNotEmpty(err); pe != nil {
		return pe
	}
	return err
}

// codePhaseNamespaceNotEmpty is the API's 409 code for an update that would
// delete, disable or move an environment whose dedicated-cluster namespace
// still holds workloads (kubero-server#1410/#1413).
const codePhaseNamespaceNotEmpty = "PHASE_NAMESPACE_NOT_EMPTY"

// blockedPhase is one entry of the 409's phases[].
type blockedPhase struct {
	Phase     string `json:"phase"`
	Kind      string `json:"kind"` // "delete" or "move"
	Cluster   string `json:"cluster"`
	To        string `json:"to,omitempty"`
	Namespace string `json:"namespace"`
	Pods      *int   `json:"pods,omitempty"`
	PVCs      *int   `json:"pvcs,omitempty"`
	Apps      *int   `json:"apps,omitempty"`
	Error     string `json:"error,omitempty"`
}

// phaseNamespaceNotEmptyError is the decoded 409 PHASE_NAMESPACE_NOT_EMPTY.
// The server sends it as a top-level body
// { statusCode, code, message, phases, confirmable? }.
type phaseNamespaceNotEmptyError struct {
	Message     string         `json:"message"`
	Phases      []blockedPhase `json:"phases"`
	Confirmable bool           `json:"confirmable"`
}

func (e *phaseNamespaceNotEmptyError) Error() string {
	return fmt.Sprintf("HTTP 409 %s: %s", codePhaseNamespaceNotEmpty, e.Message)
}

// asPhaseNamespaceNotEmpty decodes err as the 409 PHASE_NAMESPACE_NOT_EMPTY,
// or returns nil when it is anything else.
func asPhaseNamespaceNotEmpty(err error) *phaseNamespaceNotEmptyError {
	ae, ok := err.(*apiError)
	if !ok || ae.Status != 409 {
		return nil
	}
	var body struct {
		Code string `json:"code"`
		phaseNamespaceNotEmptyError
	}
	if json.Unmarshal([]byte(ae.Body), &body) != nil || body.Code != codePhaseNamespaceNotEmpty {
		return nil
	}
	return &body.phaseNamespaceNotEmptyError
}

// applyErrorDiagnostics turns an apply error into diagnostics, with a
// readable per-environment report for PHASE_NAMESPACE_NOT_EMPTY.
func applyErrorDiagnostics(summary string, err error) diag.Diagnostics {
	var diags diag.Diagnostics
	pe, ok := err.(*phaseNamespaceNotEmptyError)
	if !ok {
		diags.AddError(summary, err.Error())
		return diags
	}
	diags.AddError("Environments still have workloads", pe.detail())
	return diags
}

func (e *phaseNamespaceNotEmptyError) detail() string {
	var b strings.Builder
	b.WriteString("The update was refused because these environments' namespaces still hold workloads. Nothing was changed.\n\n")
	hasMove := false
	for _, p := range e.Phases {
		name := p.Phase
		if p.Kind == "move" {
			hasMove = true
			name += " → " + p.To
		}
		fmt.Fprintf(&b, "  - %s (cluster %s, namespace %s): %s\n", name, p.Cluster, p.Namespace, p.holds())
	}
	if len(e.Phases) == 0 && e.Message != "" {
		b.WriteString(e.Message + "\n")
	}
	b.WriteString("\n")
	if hasMove || !e.Confirmable {
		b.WriteString("Move or delete the workloads first; environments can't move to another cluster while their namespace has workloads.")
	} else {
		b.WriteString("Set confirm_phase_delete = true to delete these environments and everything in their namespaces.")
	}
	return b.String()
}

// holds describes what a blocked namespace still contains.
func (p blockedPhase) holds() string {
	if p.Error != "" {
		return "could not be checked: " + p.Error
	}
	var parts []string
	add := func(n *int, one, many string) {
		if n == nil || *n == 0 {
			return
		}
		w := many
		if *n == 1 {
			w = one
		}
		parts = append(parts, fmt.Sprintf("%d %s", *n, w))
	}
	add(p.Apps, "app", "apps")
	add(p.Pods, "pod", "pods")
	add(p.PVCs, "PVC", "PVCs")
	if len(parts) == 0 {
		return "still has workloads"
	}
	return strings.Join(parts, ", ")
}
