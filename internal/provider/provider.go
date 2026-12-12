package provider

import (
	"context"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ provider.Provider = &stackblazeProvider{}

type stackblazeProvider struct {
	version string
}

type providerModel struct {
	Endpoint types.String `tfsdk:"endpoint"`
	Token    types.String `tfsdk:"token"`
}

// New returns the provider factory used by main and by acceptance tests.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &stackblazeProvider{version: version}
	}
}

func (p *stackblazeProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "stackblaze"
	resp.Version = p.version
}

func (p *stackblazeProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manage StackBlaze projects, environments, apps and add-ons as code. In the API " +
			"and this provider a project is a `pipeline` and an environment is a `phase`. Infrastructure as Code is " +
			"switched on per project: a project created with Terraform has it on; for a project created in the " +
			"dashboard, turn it on under Project Settings > General > Infrastructure as Code.",
		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "StackBlaze base URL (the dashboard URL, e.g. `https://dashboard.stackblaze.com`). " +
					"May also be set with the `STACKBLAZE_API_URL` environment variable.",
			},
			"token": schema.StringAttribute{
				Optional:  true,
				Sensitive: true,
				MarkdownDescription: "API token (`sb_pat_...`; older `kbr_pat_...` tokens also work) created in the dashboard under Settings > API tokens. " +
					"May also be set with the `STACKBLAZE_TOKEN` environment variable.",
			},
		},
	}
}

func (p *stackblazeProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	endpoint := os.Getenv("STACKBLAZE_API_URL")
	if !cfg.Endpoint.IsNull() && cfg.Endpoint.ValueString() != "" {
		endpoint = cfg.Endpoint.ValueString()
	}
	token := os.Getenv("STACKBLAZE_TOKEN")
	if !cfg.Token.IsNull() && cfg.Token.ValueString() != "" {
		token = cfg.Token.ValueString()
	}

	if endpoint == "" {
		resp.Diagnostics.AddAttributeError(path.Root("endpoint"),
			"Missing API endpoint",
			"Set the provider `endpoint` argument or the STACKBLAZE_API_URL environment variable.")
	}
	if token == "" {
		resp.Diagnostics.AddAttributeError(path.Root("token"),
			"Missing API token",
			"Set the provider `token` argument or the STACKBLAZE_TOKEN environment variable.")
	}
	if resp.Diagnostics.HasError() {
		return
	}

	client := NewClient(endpoint, token)

	// Preflight: fail early with a clear message if the endpoint or token is
	// wrong, rather than surfacing a connection error on the first resource.
	//
	// Whether IaC is *enabled* is deliberately not checked here: it is a
	// per-project flag and no project is known at configure time. The server
	// rejects an apply to a project with IaC off, naming the project and where
	// to turn it on.
	if err := client.Ping(); err != nil {
		resp.Diagnostics.AddError("Cannot reach the StackBlaze API",
			"Check the endpoint and token. Underlying error: "+err.Error())
		return
	}

	resp.ResourceData = client
	resp.DataSourceData = client
}

func (p *stackblazeProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewPipelineResource,
		NewAppResource,
	}
}

func (p *stackblazeProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return nil
}
