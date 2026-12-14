package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/client"
	envvar "github.com/render-oss/render-mcp-server/pkg/client/envvar"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/render-oss/render-mcp-server/pkg/deploy"
	"github.com/render-oss/render-mcp-server/pkg/mcpserver"
	"github.com/render-oss/render-mcp-server/pkg/pointers"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

// Options selects optional service tools.
type Options struct {
	// SuspendResume registers suspend_service and resume_service.
	SuspendResume bool
}

func Tools(c *client.ClientWithResponses, opts Options) []server.ServerTool {
	serviceRepo := NewRepo(c)
	deployRepo := deploy.NewRepo(c)

	tools := []server.ServerTool{
		listServices(serviceRepo),
		getService(serviceRepo),
		createWebService(serviceRepo),
		createStaticSite(serviceRepo),
		createCronJob(serviceRepo),
		runCronJob(serviceRepo),
		cancelCronJobRun(serviceRepo),
		listEnvVars(serviceRepo),
		updateEnvVars(serviceRepo, deployRepo),
	}
	if opts.SuspendResume {
		tools = append(tools, suspendService(serviceRepo), resumeService(serviceRepo))
	}
	return tools
}

var serviceTypeValues = mcpserver.EnumValuesFromClientType(client.WebService, client.StaticSite, client.PrivateService, client.BackgroundWorker, client.CronJob)

func listServices(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("list_services",
			mcp.WithDescription("List all services in your Render account. "+
				"Use mode=compact, which returns only each service's id, name and type, unless you need every service's full configuration: "+
				"full output can be very large in workspaces with many services. "+
				"To see one service's full configuration, find its id with mode=compact and call get_service. "+
				"Pass type to list only the services of one type."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "List services",
				ReadOnlyHint:    pointers.From(true),
				DestructiveHint: pointers.From(false),
				OpenWorldHint:   pointers.From(false),
			}),
			mcp.WithBoolean("includePreviews",
				mcp.Description("Whether to include preview services in the response. Defaults to false."),
				mcp.DefaultBool(false),
			),
			mcp.WithString("type",
				mcp.Description("Return only services of this type."),
				mcp.Enum(serviceTypeValues...),
			),
			mcp.WithString("mode",
				mcp.Description("compact returns only id, name and type, and is recommended unless you need every service's full configuration. full returns each service's whole configuration. Defaults to full."),
				mcp.Enum("full", "compact"),
				mcp.DefaultString("full"),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			params := &client.ListServicesParams{}

			if includePreviews, ok, err := validate.OptionalToolParam[bool](request, "includePreviews"); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			} else if ok {
				params.IncludePreviews = &includePreviews
			}

			if serviceType, ok, err := validate.OptionalToolParam[string](request, "type"); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			} else if ok {
				if !client.ServiceType(serviceType).Valid() {
					return mcp.NewToolResultError(fmt.Sprintf("invalid type %q: must be one of %s", serviceType, strings.Join(serviceTypeValues, ", "))), nil
				}
				params.Type = &[]client.ServiceType{client.ServiceType(serviceType)}
			}

			mode, _, err := validate.OptionalToolParam[string](request, "mode")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if mode != "" && mode != "full" && mode != "compact" {
				return mcp.NewToolResultError(fmt.Sprintf("invalid mode %q: must be full or compact", mode)), nil
			}

			services, err := serviceRepo.ListServices(ctx, params)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			var response any = services
			if mode == "compact" {
				type compactService struct {
					Id   string             `json:"id"`
					Name string             `json:"name"`
					Type client.ServiceType `json:"type"`
				}
				compact := make([]compactService, 0, len(services))
				for _, svc := range services {
					compact = append(compact, compactService{Id: svc.Id, Name: svc.Name, Type: svc.Type})
				}
				response = compact
			}

			respJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			return mcp.NewToolResultText(string(respJSON)), nil
		},
	}
}

func getService(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("get_service",
			mcp.WithDescription("Get details about a specific service"),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Get service details",
				ReadOnlyHint:    pointers.From(true),
				DestructiveHint: pointers.From(false),
				OpenWorldHint:   pointers.From(false),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the service to retrieve"),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			serviceId, err := request.RequireString("serviceId")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			response, err := serviceRepo.GetService(ctx, serviceId)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			respJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			return mcp.NewToolResultText(string(respJSON)), nil
		},
	}
}

var rootDirOption = mcp.WithString("rootDir",
	mcp.Description("Repository subdirectory that contains the app, for example 'backend' in a monorepo. "+
		"Commands run from this directory, paths such as dockerfilePath, dockerContext and publishPath are relative to it, and auto-deploy only triggers on changes inside it. "+
		"Use this instead of prefixing commands with 'cd <dir> &&'. Omit for the repository root."),
)

func createWebService(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("create_web_service",
			mcp.WithDescription("Create a new web service in your Render account. "+
				"A web service is a public-facing service that can be accessed by users on the internet. "+
				"By default, these services are automatically deployed when the specified branch is updated "+
				"and do not require a manual trigger of a deploy. The user should only be prompted to manually trigger a deploy if auto-deploy is disabled. "+
				"This tool is currently limited to support only a subset of the web service configuration parameters. "+
				"Deploying prebuilt images from a container registry is not supported. "+
				"To create a service without those limitations, please use the dashboard at: "+config.DashboardURL()+"/web/new"),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Create web service",
				ReadOnlyHint:    pointers.From(false),
				DestructiveHint: pointers.From(false),
				IdempotentHint:  pointers.From(false),
				OpenWorldHint:   pointers.From(true),
			}),
			mcp.WithString("name",
				mcp.Required(),
				mcp.Description("A unique name for your service. This will be used to generate the service's URL if it is public."),
			),
			mcp.WithString("repo",
				mcp.Description("The repository containing the source code for your service. Must be a valid Git URL that Render can clone and deploy. Do not include the branch in the repo string. You can instead supply a 'branch' parameter."),
			),
			mcp.WithString("branch",
				mcp.Description("The repository branch to deploy. This branch will be deployed when you manually trigger deploys and when auto-deploy is enabled. If left empty, this will fall back to the default branch of the repository."),
			),
			rootDirOption,
			mcp.WithString("autoDeploy",
				mcp.Description("Whether to automatically deploy the service when the specified branch is updated. Defaults to 'yes'."),
				mcp.Enum(string(client.AutoDeployYes), string(client.AutoDeployNo)),
				mcp.DefaultString(string(client.AutoDeployYes)),
			),
			mcp.WithString("runtime",
				mcp.Required(),
				mcp.Description("The runtime environment for your service. This determines how your service is built and run."),
				mcp.Enum("node", "python", "go", "rust", "ruby", "elixir", "docker"),
			),
			mcp.WithString("plan",
				mcp.Description("The pricing plan for your service. Different plans offer different levels of resources and features."),
				mcp.Enum(mcpserver.ServicePlanEnumValues()...),
				mcp.DefaultString(string(client.PlanFree)),
			),
			mcp.WithString("buildCommand",
				mcp.Description("The command used to build your service. For example, 'npm run build' for Node.js or 'pip install -r requirements.txt' for Python. Required unless runtime is 'docker'."),
			),
			mcp.WithString("startCommand",
				mcp.Description("The command used to start your service. For example, 'npm start' for Node.js or 'gunicorn app:app' for Python. Required unless runtime is 'docker'."),
			),
			mcp.WithString("healthCheckPath",
				mcp.Description("Path Render requests to check that a new deploy is healthy before routing traffic to it, for example '/healthz'. Must start with '/'. Omit it to create the service without a health check."),
			),
			mcp.WithString("dockerfilePath",
				mcp.Description("Path to the Dockerfile, relative to rootDir (the repository root when rootDir is omitted). Defaults to './Dockerfile'. Applies when runtime is 'docker'."),
				mcp.DefaultString("./Dockerfile"),
			),
			mcp.WithString("dockerContext",
				mcp.Description("Build context directory, relative to rootDir (the repository root when rootDir is omitted). Defaults to '.'. Applies when runtime is 'docker'."),
				mcp.DefaultString("."),
			),
			mcp.WithString("dockerCommand",
				mcp.Description("Overrides the image's startup command. When omitted, uses the Dockerfile's ENTRYPOINT and CMD. An empty string also uses that default. Applies when runtime is 'docker'."),
				mcp.DefaultString(""),
			),
			mcp.WithString("region",
				mcp.Description("The geographic region where your service will be deployed. Defaults to Oregon. Choose the region closest to your users for best performance."),
				mcp.Enum(mcpserver.RegionEnumValues()...),
				mcp.DefaultString(string(client.Oregon)),
			),
			mcp.WithArray("envVars",
				mcp.Description("Environment variables to set for your service. These are exposed during builds and at runtime."),
				mcp.Items(
					map[string]interface{}{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"key", "value"},
						"properties": map[string]interface{}{
							"key": map[string]interface{}{
								"type":        "string",
								"description": "The name of the environment variable",
							},
							"value": map[string]interface{}{
								"type":        "string",
								"description": "The value of the environment variable",
							},
						},
					},
				),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			requestBody, err := createValidatedWebServiceRequest(ctx, request)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			response, err := serviceRepo.CreateService(ctx, *requestBody)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			respJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			return mcp.NewToolResultText(string(respJSON)), nil
		},
	}
}

func createValidatedWebServiceRequest(ctx context.Context, request mcp.CallToolRequest) (*client.CreateServiceJSONRequestBody, error) {
	runtime, err := validate.RequiredToolParam[string](request, "runtime")
	if err != nil {
		return nil, err
	}

	envSpecificDetails, err := validatedWebServiceRuntimeDetails(request, client.ServiceRuntime(runtime))
	if err != nil {
		return nil, err
	}

	webServiceDetailsPOST := client.WebServiceDetailsPOST{
		Runtime:            client.ServiceRuntime(runtime),
		EnvSpecificDetails: envSpecificDetails,
	}

	if plan, ok, err := validate.OptionalToolParam[string](request, "plan"); err != nil {
		return nil, err
	} else if ok {
		servicePlan, err := validate.ServicePlan(plan)
		if err != nil {
			return nil, err
		}
		webServiceDetailsPOST.Plan = (*client.Plan)(servicePlan)
	} else {
		webServiceDetailsPOST.Plan = pointers.From(client.Plan("free"))
	}

	if region, ok, err := validate.OptionalToolParam[string](request, "region"); err != nil {
		return nil, err
	} else if ok {
		webServiceDetailsPOST.Region = (*client.Region)(&region)
	}

	if path, ok, err := validate.OptionalToolParam[string](request, "healthCheckPath"); err != nil {
		return nil, err
	} else if ok {
		if !strings.HasPrefix(path, "/") {
			return nil, fmt.Errorf("healthCheckPath must start with '/', for example '/healthz'; got %q. Omit it to create the service without a health check", path)
		}
		webServiceDetailsPOST.HealthCheckPath = &path
	}

	serviceDetails := client.ServicePOST_ServiceDetails{}
	if err = serviceDetails.FromWebServiceDetailsPOST(webServiceDetailsPOST); err != nil {
		return nil, err
	}

	return validatedCreateServiceRequest(ctx, request, client.WebService, &serviceDetails)
}

func validatedWebServiceRuntimeDetails(
	request mcp.CallToolRequest,
	runtime client.ServiceRuntime,
) (*client.EnvSpecificDetailsPOST, error) {
	var details client.EnvSpecificDetailsPOST
	if runtime != client.ServiceRuntimeDocker {
		commands, err := validatedNativeCommands(request)
		if err != nil {
			return nil, err
		}
		if err := details.FromNativeEnvironmentDetailsPOST(commands); err != nil {
			return nil, err
		}
		return &details, nil
	}

	settings, err := validatedDockerSettings(request)
	if err != nil {
		return nil, err
	}

	if err := details.FromDockerDetailsPOST(client.DockerDetailsPOST{
		DockerfilePath: &settings.dockerfilePath,
		DockerContext:  &settings.dockerContext,
		DockerCommand:  &settings.dockerCommand,
	}); err != nil {
		return nil, err
	}
	return &details, nil
}

type dockerSettings struct {
	dockerfilePath string
	dockerContext  string
	dockerCommand  string
}

func validatedDockerSettings(request mcp.CallToolRequest) (dockerSettings, error) {
	settings := dockerSettings{
		dockerfilePath: "./Dockerfile",
		dockerContext:  ".",
		dockerCommand:  "",
	}

	path, hasPath, err := validate.OptionalToolParam[string](request, "dockerfilePath")
	if err != nil {
		return dockerSettings{}, err
	}
	if hasPath {
		settings.dockerfilePath = path
	}

	buildContext, hasContext, err := validate.OptionalToolParam[string](request, "dockerContext")
	if err != nil {
		return dockerSettings{}, err
	}
	if hasContext {
		settings.dockerContext = buildContext
	}

	command, hasCommand, err := validate.OptionalToolParam[string](request, "dockerCommand")
	if err != nil {
		return dockerSettings{}, err
	}
	if hasCommand {
		settings.dockerCommand = command
	}

	return settings, nil
}

func validatedNativeCommands(request mcp.CallToolRequest) (client.NativeEnvironmentDetailsPOST, error) {
	buildCommand, err := validate.RequiredToolParam[string](request, "buildCommand")
	if err != nil {
		return client.NativeEnvironmentDetailsPOST{}, err
	}
	startCommand, err := validate.RequiredToolParam[string](request, "startCommand")
	if err != nil {
		return client.NativeEnvironmentDetailsPOST{}, err
	}
	return client.NativeEnvironmentDetailsPOST{
		BuildCommand: buildCommand,
		StartCommand: startCommand,
	}, nil
}

func validatedCreateServiceRequest(ctx context.Context, request mcp.CallToolRequest, serviceType client.ServiceType, serviceDetails *client.ServicePOST_ServiceDetails) (*client.CreateServiceJSONRequestBody, error) {
	name, err := validate.RequiredToolParam[string](request, "name")
	if err != nil {
		return nil, err
	}
	ownerId, err := session.FromContext(ctx).GetWorkspace(ctx)
	if err != nil {
		return nil, err
	}

	requestBody := &client.CreateServiceJSONRequestBody{
		Name:           name,
		OwnerId:        ownerId,
		Type:           serviceType,
		ServiceDetails: serviceDetails,
	}

	if repo, ok, err := validate.OptionalToolParam[string](request, "repo"); err != nil {
		return nil, err
	} else if ok {
		requestBody.Repo = &repo
	}

	if branch, ok, err := validate.OptionalToolParam[string](request, "branch"); err != nil {
		return nil, err
	} else if ok {
		requestBody.Branch = &branch
	}

	if autoDeploy, ok, err := validate.OptionalToolParam[string](request, "autoDeploy"); err != nil {
		return nil, err
	} else if ok {
		requestBody.AutoDeploy = (*client.AutoDeploy)(&autoDeploy)
	}

	if rootDir, ok, err := validate.OptionalToolParam[string](request, "rootDir"); err != nil {
		return nil, err
	} else if ok {
		rootDir = strings.TrimSpace(rootDir)
		if rootDir == "" || strings.HasPrefix(rootDir, "/") {
			return nil, fmt.Errorf("rootDir must be a subdirectory path relative to the repository root, for example 'backend'; got %q. Omit it to use the repository root", rootDir)
		}
		requestBody.RootDir = &rootDir
	}

	if envVars, ok, err := validate.EnvVars(request); err != nil {
		return nil, err
	} else if ok {
		requestBody.EnvVars = &envVars
	}

	return requestBody, nil
}

func createStaticSite(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("create_static_site",
			mcp.WithDescription("Create a new static site in your Render account. "+
				"Apps that consist entirely of statically served assets (commonly HTML, CSS, and JS). "+
				"Static sites have a public onrender.com subdomain and are served over a global CDN. "+
				"Create a static site if you're building with a framework like: Create React App, Vue.js, Gatsby, etc."+
				"This tool is currently limited to support only a subset of the static site configuration parameters."+
				"To create a static site without those limitations, please use the dashboard at: "+config.DashboardURL()+"/static/new"),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Create static site",
				ReadOnlyHint:    pointers.From(false),
				DestructiveHint: pointers.From(false),
				IdempotentHint:  pointers.From(false),
				OpenWorldHint:   pointers.From(true),
			}),
			mcp.WithString("name",
				mcp.Required(),
				mcp.Description("A unique name for your service. This will be used to generate the service's URL if it is public."),
			),
			mcp.WithString("repo",
				mcp.Description("The repository containing the source code for your service. Must be a valid Git URL that Render can clone and deploy. Do not include the branch in the repo string. You can instead supply a 'branch' parameter."),
			),
			mcp.WithString("branch",
				mcp.Description("The repository branch to deploy. This branch will be deployed when you manually trigger deploys and when auto-deploy is enabled. If left empty, this will fall back to the default branch of the repository."),
			),
			rootDirOption,
			mcp.WithString("autoDeploy",
				mcp.Description("Whether to automatically deploy the service when the specified branch is updated. Defaults to 'yes'."),
				mcp.Enum(string(client.AutoDeployYes), string(client.AutoDeployNo)),
				mcp.DefaultString(string(client.AutoDeployYes)),
			),
			mcp.WithString("buildCommand",
				mcp.Required(),
				mcp.Description("Render runs this command to build your app before each deploy. For example, 'yarn; yarn build' a React app."),
			),
			mcp.WithString("publishPath",
				mcp.Description("The relative path of the directory containing built assets to publish. Examples: ./, ./build, dist and frontend/build. This is the directory that will be served to the public."),
				mcp.DefaultString("public"),
			),
			mcp.WithArray("envVars",
				mcp.Description("Environment variables to set for your service. These are exposed during builds and at runtime."),
				mcp.Items(
					map[string]interface{}{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"key", "value"},
						"properties": map[string]interface{}{
							"key": map[string]interface{}{
								"type":        "string",
								"description": "The name of the environment variable",
							},
							"value": map[string]interface{}{
								"type":        "string",
								"description": "The value of the environment variable",
							},
						},
					},
				),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			requestBody, err := createValidatedStaticSiteRequest(ctx, request)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			response, err := serviceRepo.CreateService(ctx, *requestBody)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			respJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			return mcp.NewToolResultText(string(respJSON)), nil
		},
	}
}

func createValidatedStaticSiteRequest(ctx context.Context, request mcp.CallToolRequest) (*client.CreateServiceJSONRequestBody, error) {
	buildCommand, err := validate.RequiredToolParam[string](request, "buildCommand")
	if err != nil {
		return nil, err
	}

	staticSiteDetailsPOST := client.StaticSiteDetailsPOST{
		BuildCommand: &buildCommand,
	}

	if publishPath, ok, err := validate.OptionalToolParam[string](request, "publishPath"); err != nil {
		return nil, err
	} else if ok {
		staticSiteDetailsPOST.PublishPath = &publishPath
	}

	serviceDetails := client.ServicePOST_ServiceDetails{}
	if err = serviceDetails.FromStaticSiteDetailsPOST(staticSiteDetailsPOST); err != nil {
		return nil, err
	}

	return validatedCreateServiceRequest(ctx, request, client.StaticSite, &serviceDetails)
}

func createCronJob(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("create_cron_job",
			mcp.WithDescription("Create a new cron job in your Render account. "+
				"A cron job is a scheduled task that runs on a recurring schedule specified using cron syntax. "+
				"Cron jobs are ideal for simple recurring tasks like periodic cleanup operations, sending scheduled emails, or generating reports. "+
				"For on-demand or multi-step durable background jobs, use create_workflow instead. "+
				"By default, these services are automatically deployed when the specified branch is updated. "+
				"This tool is currently limited to support only a subset of the cron job configuration parameters. "+
				"Deploying prebuilt images from a container registry is not supported. "+
				"To create a cron job without those limitations, please use the dashboard at: "+config.DashboardURL()+"/create"),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Create cron job",
				ReadOnlyHint:    pointers.From(false),
				DestructiveHint: pointers.From(false),
				IdempotentHint:  pointers.From(false),
				OpenWorldHint:   pointers.From(true),
			}),
			mcp.WithString("name",
				mcp.Required(),
				mcp.Description("A unique name for your cron job."),
			),
			mcp.WithString("schedule",
				mcp.Required(),
				mcp.Description("The cron schedule expression that determines when the job runs. "+
					"Uses standard cron syntax with 5 fields: minute (0-59), hour (0-23), day of month (1-31), month (1-12), day of week (0-6, Sunday=0). "+
					"Examples: '0 0 * * *' (daily at midnight), '*/15 * * * *' (every 15 minutes), '0 9 * * 1-5' (weekdays at 9am), '0 0 1 * *' (first day of each month at midnight). "+
					"For natural language requests like 'every hour' or 'daily at 3pm', convert to cron syntax."),
			),
			mcp.WithString("repo",
				mcp.Description("The repository containing the source code for your cron job. Must be a valid Git URL that Render can clone and deploy. Do not include the branch in the repo string. You can instead supply a 'branch' parameter."),
			),
			mcp.WithString("branch",
				mcp.Description("The repository branch to deploy. This branch will be deployed when you manually trigger deploys and when auto-deploy is enabled. If left empty, this will fall back to the default branch of the repository."),
			),
			rootDirOption,
			mcp.WithString("autoDeploy",
				mcp.Description("Whether to automatically deploy the cron job when the specified branch is updated. Defaults to 'yes'."),
				mcp.Enum(string(client.AutoDeployYes), string(client.AutoDeployNo)),
				mcp.DefaultString(string(client.AutoDeployYes)),
			),
			mcp.WithString("runtime",
				mcp.Required(),
				mcp.Description("The runtime environment for your cron job. This determines how your job is built and run."),
				mcp.Enum("node", "python", "go", "rust", "ruby", "elixir", "docker"),
			),
			mcp.WithString("plan",
				mcp.Description("The pricing plan for your cron job. Different plans offer different levels of resources and features."),
				mcp.Enum(mcpserver.ServicePlanEnumValues()...),
				mcp.DefaultString(string(client.PlanStarter)),
			),
			mcp.WithString("buildCommand",
				mcp.Description("The command used to build your cron job. For example, 'npm install' for Node.js or 'pip install -r requirements.txt' for Python. Required unless runtime is 'docker'."),
			),
			mcp.WithString("startCommand",
				mcp.Description("The command that runs when your cron job executes. For example, 'node scripts/cleanup.js' for Node.js or 'python scripts/process_data.py' for Python. Required unless runtime is 'docker'."),
			),
			mcp.WithString("dockerfilePath",
				mcp.Description("Path to the Dockerfile, relative to rootDir (the repository root when rootDir is omitted). Defaults to './Dockerfile'. Applies when runtime is 'docker'."),
				mcp.DefaultString("./Dockerfile"),
			),
			mcp.WithString("dockerContext",
				mcp.Description("Build context directory, relative to rootDir (the repository root when rootDir is omitted). Defaults to '.'. Applies when runtime is 'docker'."),
				mcp.DefaultString("."),
			),
			mcp.WithString("dockerCommand",
				mcp.Description("Overrides the image's startup command. When omitted, uses the Dockerfile's ENTRYPOINT and CMD. An empty string also uses that default. Applies when runtime is 'docker'."),
				mcp.DefaultString(""),
			),
			mcp.WithString("region",
				mcp.Description("The geographic region where your cron job will be deployed. Defaults to Oregon."),
				mcp.Enum(mcpserver.RegionEnumValues()...),
				mcp.DefaultString(string(client.Oregon)),
			),
			mcp.WithArray("envVars",
				mcp.Description("Environment variables to set for your cron job. These are exposed during builds and at runtime."),
				mcp.Items(
					map[string]interface{}{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"key", "value"},
						"properties": map[string]interface{}{
							"key": map[string]interface{}{
								"type":        "string",
								"description": "The name of the environment variable",
							},
							"value": map[string]interface{}{
								"type":        "string",
								"description": "The value of the environment variable",
							},
						},
					},
				),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			requestBody, err := createValidatedCronJobRequest(ctx, request)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			response, err := serviceRepo.CreateService(ctx, *requestBody)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			respJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			return mcp.NewToolResultText(string(respJSON)), nil
		},
	}
}

func createValidatedCronJobRequest(ctx context.Context, request mcp.CallToolRequest) (*client.CreateServiceJSONRequestBody, error) {
	runtime, err := validate.RequiredToolParam[string](request, "runtime")
	if err != nil {
		return nil, err
	}

	envSpecificDetails, err := validatedCronJobRuntimeDetails(request, client.ServiceRuntime(runtime))
	if err != nil {
		return nil, err
	}

	schedule, err := validate.RequiredToolParam[string](request, "schedule")
	if err != nil {
		return nil, err
	}

	if err := validate.CronSchedule(schedule); err != nil {
		return nil, err
	}

	cronJobDetailsPOST := client.CronJobDetailsPOST{
		Runtime:            client.ServiceRuntime(runtime),
		Schedule:           schedule,
		EnvSpecificDetails: envSpecificDetails,
	}

	if plan, ok, err := validate.OptionalToolParam[string](request, "plan"); err != nil {
		return nil, err
	} else if ok {
		servicePlan, err := validate.ServicePlan(plan)
		if err != nil {
			return nil, err
		}
		cronJobDetailsPOST.Plan = servicePlan
	}

	if region, ok, err := validate.OptionalToolParam[string](request, "region"); err != nil {
		return nil, err
	} else if ok {
		cronJobDetailsPOST.Region = (*client.Region)(&region)
	}

	serviceDetails := client.ServicePOST_ServiceDetails{}
	if err = serviceDetails.FromCronJobDetailsPOST(cronJobDetailsPOST); err != nil {
		return nil, err
	}

	return validatedCreateServiceRequest(ctx, request, client.CronJob, &serviceDetails)
}

func validatedCronJobRuntimeDetails(
	request mcp.CallToolRequest,
	runtime client.ServiceRuntime,
) (*client.EnvSpecificDetails, error) {
	var details client.EnvSpecificDetails
	if runtime != client.ServiceRuntimeDocker {
		commands, err := validatedNativeCommands(request)
		if err != nil {
			return nil, err
		}
		if err := details.FromNativeEnvironmentDetails(client.NativeEnvironmentDetails{
			BuildCommand: commands.BuildCommand,
			StartCommand: commands.StartCommand,
		}); err != nil {
			return nil, err
		}
		return &details, nil
	}

	settings, err := validatedDockerSettings(request)
	if err != nil {
		return nil, err
	}

	if err := details.FromDockerDetails(client.DockerDetails{
		DockerfilePath: settings.dockerfilePath,
		DockerContext:  settings.dockerContext,
		DockerCommand:  settings.dockerCommand,
	}); err != nil {
		return nil, err
	}
	return &details, nil
}

func updateWebService() server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("update_web_service",
			mcp.WithDescription("Update an existing web service in your Render account."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Update web service",
				ReadOnlyHint:    pointers.From(true),
				DestructiveHint: pointers.From(false),
				IdempotentHint:  pointers.From(true),
				OpenWorldHint:   pointers.From(false),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the service to update"),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			serviceId, err := validate.RequiredToolParam[string](request, "serviceId")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			// Return a message indicating direct updates are not supported via MCP server
			return mcp.NewToolResultText(
				"Updating a service directly is not supported. Please make changes using the dashboard or the API.\n\n" +
					"Dashboard URL: " + config.DashboardURL() + "/web/" + serviceId + "/settings"), nil
		},
	}
}

func updateStaticSite() server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("update_static_site",
			mcp.WithDescription("Update an existing static site in your Render account."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Update static site",
				ReadOnlyHint:    pointers.From(true),
				DestructiveHint: pointers.From(false),
				IdempotentHint:  pointers.From(true),
				OpenWorldHint:   pointers.From(false),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the service to update"),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			serviceId, err := validate.RequiredToolParam[string](request, "serviceId")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			// Return a message indicating direct updates are not supported via MCP server
			return mcp.NewToolResultText(
				"Updating a static site directly is not supported. Please make changes using the dashboard or the API.\n\n" +
					"Dashboard URL: " + config.DashboardURL() + "/static/" + serviceId + "/settings"), nil
		},
	}
}

func updateCronJob() server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("update_cron_job",
			mcp.WithDescription("Update an existing cron job in your Render account."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Update cron job",
				ReadOnlyHint:    pointers.From(true),
				DestructiveHint: pointers.From(false),
				IdempotentHint:  pointers.From(true),
				OpenWorldHint:   pointers.From(false),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the service to update"),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			serviceId, err := validate.RequiredToolParam[string](request, "serviceId")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			// Return a message indicating direct updates are not supported via MCP server
			return mcp.NewToolResultText(
				"Updating a cron job directly is not supported. Please make changes using the dashboard or the API.\n\n" +
					"Dashboard URL: " + config.DashboardURL() + "/cron/" + serviceId + "/settings"), nil
		},
	}
}

func runCronJob(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("run_cron_job",
			mcp.WithDescription("Start a run of a cron job now, outside its schedule. "+
				"The run uses the cron job's currently deployed build, command, and environment "+
				"variables. It does not build or deploy new code: if the cron job needs a code or "+
				"config change first, use trigger_deploy and wait for the deploy to go live. "+
				"Do not use this to make a scheduled run happen; the schedule already does that.\n\n"+
				"A cron job runs at most one run at a time, and starting a new run cancels the one "+
				"in progress. This tool checks for an in-progress run and refuses if it finds one, "+
				"unless cancelActiveRun is true.\n\n"+
				"Returns the new run (usually with status \"pending\") and, if one was canceled, "+
				"the canceled run. Before returning, the tool waits up to about 20 seconds for the "+
				"run to be recorded as started, so that a later run_cron_job call can see it. If "+
				"the result has a warning, the run was not recorded in time: do not call "+
				"run_cron_job for this cron job again until the warning says it is safe. "+
				"The run continues after this tool returns. To see its output, "+
				"call list_logs with the cron job's ID in resource. To see how it ended, call "+
				"list_events with eventTypes cron_job_run_ended."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Run cron job",
				ReadOnlyHint:    pointers.From(false),
				DestructiveHint: pointers.From(true),
				IdempotentHint:  pointers.From(false),
				OpenWorldHint:   pointers.From(true),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the cron job to run (starts with crn-). Use list_services "+
					"to find it."),
			),
			mcp.WithBoolean("cancelActiveRun",
				mcp.Description("Whether to cancel a run that is already in progress so the new run "+
					"can start. Defaults to false, which makes the tool refuse and report the "+
					"in-progress run instead. Set it to true only after the user agrees to cancel "+
					"that run; canceling can leave the job's work half done."),
				mcp.DefaultBool(false),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			serviceId, err := validate.RequiredToolParam[string](request, "serviceId")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			cancelActiveRun, _, err := validate.OptionalToolParam[bool](request, "cancelActiveRun")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			result, err := serviceRepo.RunCronJob(ctx, serviceId, cancelActiveRun)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			respJSON, err := json.Marshal(result)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			return mcp.NewToolResultText(string(respJSON)), nil
		},
	}
}

func cancelCronJobRun(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("cancel_cron_job_run",
			mcp.WithDescription("Cancel the in-progress run of a cron job. Canceling stops the run "+
				"partway, which can leave its work half done, so confirm with the user first. "+
				"It does not pause the schedule: the next scheduled run still starts on time. "+
				"Afterward, list_events with eventTypes cron_job_run_ended shows the run as canceled."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Cancel cron job run",
				ReadOnlyHint:    pointers.From(false),
				DestructiveHint: pointers.From(true),
				IdempotentHint:  pointers.From(true),
				OpenWorldHint:   pointers.From(true),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the cron job whose run to cancel (starts with crn-)."),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			serviceId, err := validate.RequiredToolParam[string](request, "serviceId")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			if err := serviceRepo.CancelCronJobRun(ctx, serviceId); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			respJSON, err := json.Marshal(map[string]any{"serviceId": serviceId, "canceled": true})
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			return mcp.NewToolResultText(string(respJSON)), nil
		},
	}
}

func suspendService(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("suspend_service",
			mcp.WithDescription("Suspend a service: take it offline without deleting it. Works "+
				"on web services, private services, background workers, static sites, and cron "+
				"jobs. A suspended service stops running and stops serving traffic, a static "+
				"site stops being served, and a cron job stops running on its schedule. "+
				"Suspending also cancels a deploy or cron job run that is in progress.\n\n"+
				"Suspending is reversible: the service, its settings, environment variables, "+
				"and disk are kept, and resume_service brings it back. It does not delete "+
				"anything, and it does not suspend a Postgres database or Key Value instance "+
				"the service uses; those keep running. Pull request previews of the service are "+
				"suspended with it.\n\n"+
				"This causes downtime, so confirm with the user before suspending anything "+
				"that could be in production use: for example a service with a custom domain, "+
				"a name or environment that says production, or one you did not create in this "+
				"conversation. Do not use it to restart a service or to stop one failing "+
				"deploy.\n\n"+
				"Safe to repeat: if the service is already suspended, the result has status "+
				"already_suspended and says who suspended it."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Suspend service",
				ReadOnlyHint:    pointers.From(false),
				DestructiveHint: pointers.From(true),
				IdempotentHint:  pointers.From(true),
				OpenWorldHint:   pointers.From(true),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the service to suspend (starts with srv- or crn-). "+
					"Use list_services to find it. Postgres and Key Value IDs are not accepted."),
			),
		),
		Handler: suspensionHandler(serviceRepo.SuspendService),
	}
}

func resumeService(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("resume_service",
			mcp.WithDescription("Resume a service that a user suspended, with suspend_service or "+
				"in the Render Dashboard. Most services come back through a new deploy, which "+
				"for a service built from a Git repo builds the latest commit on its branch, "+
				"so the code that comes back can be newer than what was running when it was "+
				"suspended. Such a service is not serving again until that deploy is live: "+
				"follow it with list_deploys. A service on the free plan resumes without a new "+
				"deploy; get_service shows suspended as not_suspended once it is back. Pull "+
				"request previews that were suspended with the service are resumed with it.\n\n"+
				"This only works on a suspension a user made. get_service lists who suspended "+
				"a service in suspenders. If Render suspended it for billing (suspenders "+
				"contains billing), resume_service will not work: the user has to fix the "+
				"workspace's billing in the Render Dashboard first. The same goes for admin, "+
				"unknown, and any suspender this tool does not recognize. In those cases the "+
				"tool changes nothing and returns an error that says what to do.\n\n"+
				"Safe to repeat: if the service is not suspended, the result has status "+
				"not_suspended and nothing is changed."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:        "Resume service",
				ReadOnlyHint: pointers.From(false),
				// Resuming starts a deploy, which can ship a newer commit.
				DestructiveHint: pointers.From(true),
				IdempotentHint:  pointers.From(true),
				OpenWorldHint:   pointers.From(true),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the service to resume (starts with srv- or crn-). "+
					"Use list_services to find it. Postgres and Key Value IDs are not accepted."),
			),
		),
		Handler: suspensionHandler(serviceRepo.ResumeService),
	}
}

// suspensionHandler is the handler shared by suspend_service and
// resume_service, which differ only in the repo method they call.
func suspensionHandler(
	change func(ctx context.Context, serviceId string) (*SuspensionResult, error),
) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		serviceId, err := validate.RequiredToolParam[string](request, "serviceId")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		// A padded ID would slip past the datastore ID check and come back
		// from the API as a bare 404.
		serviceId = strings.TrimSpace(serviceId)
		if serviceId == "" {
			return mcp.NewToolResultError("serviceId is empty. Pass the ID of the service; " +
				"list_services returns it"), nil
		}

		result, err := change(ctx, serviceId)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		respJSON, err := json.Marshal(result)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		return mcp.NewToolResultText(string(respJSON)), nil
	}
}

func listEnvVars(serviceRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("list_environment_variables",
			mcp.WithDescription("List the names of the environment variables set on a service. "+
				"Returns key names only, never values, so it is safe for read-only audits and "+
				"for checking whether a required key is set before a deploy. Variables that come "+
				"from linked environment groups are not included. To check or copy a value, ask "+
				"the user to look in the Render Dashboard. Before changing a variable, use this to "+
				"confirm its exact name, then call update_environment_variables without replace "+
				"so the other variables are kept."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "List environment variable names",
				ReadOnlyHint:    pointers.From(true),
				DestructiveHint: pointers.From(false),
				IdempotentHint:  pointers.From(true),
				OpenWorldHint:   pointers.From(false),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the service. Use list_services to find it. "+
					"Postgres and Key Value IDs are not accepted."),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			serviceId, err := validate.RequiredToolParam[string](request, "serviceId")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			serviceId = strings.TrimSpace(serviceId)
			if serviceId == "" {
				return mcp.NewToolResultError("serviceId is empty. Pass the ID of the service; " +
					"list_services returns it"), nil
			}

			keys, err := serviceRepo.ListEnvVarKeys(ctx, serviceId)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			respJSON, err := json.Marshal(map[string]any{"serviceId": serviceId, "keys": keys})
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(string(respJSON)), nil
		},
	}
}

func updateEnvVars(serviceRepo *Repo, deployRepo *deploy.Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("update_environment_variables",
			mcp.WithDescription("Update environment variables for a service, then deploy it. "+
				"By default, environment variables passed in will be merged with the service's "+
				"existing environment variables. This makes it safe to update environment variables "+
				"without pulling the existing ones into the MCP host's context. "+
				"To replace all existing environment variables, set the 'replace' parameter to 'true'. "+
				"By default this tool triggers a deploy of the service's latest commit on its configured branch, "+
				"even when autoDeploy is off, and returns that deploy so you can follow it with get_deploy. "+
				"Do not call trigger_deploy afterwards; that queues a second deploy. "+
				"Set 'deploy' to false to save the variables without deploying, for example to batch several "+
				"changes into one later deploy. Saved values apply only to deploys started after the save."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Update environment variables",
				ReadOnlyHint:    pointers.From(false),
				DestructiveHint: pointers.From(true),
				OpenWorldHint:   pointers.From(true),
			}),
			mcp.WithString("serviceId",
				mcp.Required(),
				mcp.Description("The ID of the service to update"),
			),
			mcp.WithBoolean("replace",
				mcp.Description("Whether to replace all existing environment variables with the "+
					"provided list, or merge with the existing ones. Defaults to false."),
				mcp.DefaultBool(false),
			),
			mcp.WithBoolean("deploy",
				mcp.Description("Whether to trigger a deploy after saving the variables. Defaults to true. "+
					"When false, the new values take effect on the service's next deploy."),
				mcp.DefaultBool(true),
			),
			mcp.WithArray("envVars",
				mcp.Required(),
				mcp.Description("The list of environment variables to update or set for the service."),
				mcp.Items(
					map[string]interface{}{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"key", "value"},
						"properties": map[string]interface{}{
							"key": map[string]interface{}{
								"type":        "string",
								"description": "The name of the environment variable",
							},
							"value": map[string]interface{}{
								"type":        "string",
								"description": "The value of the environment variable",
							},
						},
					},
				),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			serviceId, err := validate.RequiredToolParam[string](request, "serviceId")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			var envVars []envvar.EnvVarInput
			var ok bool
			if envVars, ok, err = validate.EnvVars(request); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			} else if !ok {
				return mcp.NewToolResultError("Environment variables are required"), nil
			}

			var envVarsToSet []envvar.EnvVarInput

			replace, _, err := validate.OptionalToolParam[bool](request, "replace")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			if replace {
				envVarsToSet = envVars
			} else {
				oldEnvVars, err := serviceRepo.ListEnvVars(ctx, serviceId, &client.GetEnvVarsForServiceParams{})
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				envVarsToSet, err = mergeEnvVars(oldEnvVars, envVars)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
			}

			shouldDeploy, ok, err := validate.OptionalToolParam[bool](request, "deploy")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			_, err = serviceRepo.UpdateEnvVars(ctx, serviceId, envVarsToSet)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			if ok && !shouldDeploy {
				return mcp.NewToolResultText("Environment variables updated. No deploy was triggered; " +
					"the new values take effect on the service's next deploy."), nil
			}

			triggeredDeploy, err := deployRepo.TriggerDeploy(ctx, serviceId, false)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			var responseText string
			if triggeredDeploy == nil {
				responseText = "Environment variables updated. A deploy was requested to pick up the changes; " +
					"the request was accepted but the deploy has not been created yet. " +
					"Use list_deploys to check on the service's deploys."
			} else {
				deployJSON, err := json.Marshal(triggeredDeploy)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				responseText = "Environment variables updated. A new deploy has been triggered to pick up the changes.\n\n"
				responseText += "Response from deploying service: " + string(deployJSON)
			}

			return mcp.NewToolResultText(responseText), nil
		},
	}
}

func mergeEnvVars(oldEnvVars []*client.EnvVar, envVarInputs []envvar.EnvVarInput) ([]envvar.EnvVarInput, error) {
	envVarMap := make(map[string]string)
	for _, envVar := range oldEnvVars {
		envVarMap[envVar.Key] = envVar.Value
	}

	for _, envVarInput := range envVarInputs {
		envVar, err := envVarInput.AsEnvVarKeyValue()
		if err != nil {
			return nil, err
		}
		envVarMap[envVar.Key] = envVar.Value
	}

	// Convert map back to list
	var mergedEnvVars []envvar.EnvVarInput
	for k, v := range envVarMap {
		var envVarInput envvar.EnvVarInput
		err := envVarInput.FromEnvVarKeyValue(envvar.EnvVarKeyValue{
			Key:   k,
			Value: v,
		})
		if err != nil {
			return nil, err
		}
		mergedEnvVars = append(mergedEnvVars, envVarInput)
	}

	return mergedEnvVars, nil
}
