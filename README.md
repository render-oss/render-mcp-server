# Render MCP Server

## Overview

The Render MCP Server is a [Model Context Protocol (MCP)](https://modelcontextprotocol.io/introduction)
server that allows you to interact with your Render resources via LLMs.

## Getting Started

Get started with the MCP server by following the official docs: https://render.com/docs/mcp-server

## Logging

Application logs are written as JSON to stderr. Set `LOG_LEVEL` to `DEBUG`, `INFO`, `WARN`, or
`ERROR` to control verbosity; the default is `INFO`. Invalid levels fail startup.
HTTP access logs, Render API error responses, expected SDK request failures, tool diagnostics,
and HTTP SDK transport informational messages are emitted at `DEBUG`.
Unexpected server failures are emitted at `ERROR`.

Set `TOOL_CALL_LOG_LEVEL` to choose the severity of tool-call completion events. It defaults
to `DEBUG`; set it to `INFO` to collect completion events without enabling DEBUG diagnostics.
`LOG_LEVEL` still filters these events. Empty or invalid values fall back to `DEBUG`, with
a startup warning for invalid input. The setting is read once at startup.

## Protocol Support

The server supports Streamable HTTP and stdio with MCP protocol versions
`2025-11-25`, `2025-06-18`, `2025-03-26`, and `2024-11-05`.
Stdio also supports the sessionless protocol `2026-07-28`. Streamable HTTP
requires the initialize handshake with one of the versions listed above.

## Use Cases

- Creating and managing web services, static sites, cron jobs, and databases on Render
- Monitoring application logs and deployment status to help troubleshoot issues
- Monitoring service performance metrics for debugging, capacity planning, and optimization
- Querying your Postgres databases directly inside an LLM

## Feedback

Please leave feedback via
[filing a GitHub issue](https://github.com/render-oss/render-mcp-server/issues) if you have any
feature requests, bug reports, suggestions, comments, or concerns.

## Tools

### Workspaces

- **list_workspaces** - List the workspaces that you have access to

  - No parameters required

- **select_workspace** - Select a workspace to use

  - `ownerID`: The ID of the workspace to select (string, required). Kept as `ownerID` so
    existing callers of this deprecated tool keep working; new code should pass `workspaceId`
    on each resource tool call instead.

- **get_selected_workspace** - Get the currently selected workspace. If none is selected, it
  returns a normal result that says so and explains how to choose one.
  - No parameters required

Every resource tool also accepts an optional `workspaceId`. After the user confirms a workspace from
`list_workspaces`, pass that `workspaceId` on each related tool call. This keeps the target workspace
explicit across MCP reconnects and transport-session changes. If `workspaceId` is omitted, the server
temporarily falls back to the workspace selected in the current MCP session. That implicit
session-based behavior is deprecated and is scheduled for removal. When no workspace is selected, a
call uses the credential's workspace if it can access exactly one, without saving it to the session. With
`FEATURES_ENABLED=resource-workspace`, a read-only tool call with no workspace selected that names resources (`serviceId`,
`postgresId`, `keyValueId`, `blueprintId`, `resourceId`, or up to 10 service, Postgres or Key Value IDs in
`resource`) runs in their workspace only if every one is found and they all belong to the same workspace.
If a resource is not found or the resources span workspaces, the call fails with an error naming the
resource to fix. Tools that change
resources, such as `trigger_deploy`, always need the `workspaceId` the user confirmed.

### Projects

- **list_projects** - List the projects in the workspace

  - `cursor`: Where to continue a previous call that reported more projects (string, optional)

  Each project returns its `id`, `name`, `ownerId`, `environmentIds`, `createdAt`, and `updatedAt`. Services, Postgres instances, and Key Value instances report the environment they belong to as `environmentId`, so match those IDs to see what a project contains. Environment names are not returned.

  One call returns at most 32 KB of projects. When more exist, the response ends with a cursor to pass to the next call.

### Services

- **list_services** - List all services in your Render account

  - `includePreviews`: Whether to include preview services, defaults to false (boolean, optional)
  - `type`: Return only services of this type (string, optional). Accepted values: `web_service`, `static_site`, `private_service`, `background_worker`, `cron_job`
  - `mode`: `full` returns each service's whole configuration, `compact` returns only `id`, `name` and `type`; defaults to `full` (string, optional)

- **get_service** - Get details about a specific service

  - `serviceId`: The ID of the service to retrieve (string, required)

- **create_web_service** - Create a new web service in your Render account

  - `name`: A unique name for your service (string, required)
  - `runtime`: Runtime environment for your service (string, required). Accepted values:
    - `node`
    - `python`
    - `go`
    - `rust`
    - `ruby`
    - `elixir`
    - `docker`
  - `buildCommand`: Command used to build your service (string, required unless runtime is `docker`)
  - `startCommand`: Command used to start your service (string, required unless runtime is `docker`)
  - `healthCheckPath`: Path Render requests to check a new deploy is healthy, for example `/healthz` (string, optional). Must start with `/`; omit it for no health check.
  - `dockerfilePath`: Path to the Dockerfile relative to `rootDir`, or the repository root when `rootDir` is omitted (string, optional). Defaults to `./Dockerfile`. Applies when runtime is `docker`.
  - `dockerContext`: Build context directory relative to `rootDir`, or the repository root when `rootDir` is omitted (string, optional). Defaults to `.`. Applies when runtime is `docker`.
  - `dockerCommand`: Override for the image's startup command (string, optional). When omitted, uses the Dockerfile's `ENTRYPOINT` and `CMD`. An empty string also uses that default. Applies when runtime is `docker`.
  - `repo`: Repository containing source code (string, optional)
  - `branch`: Repository branch to deploy (string, optional)
  - `rootDir`: Repository subdirectory containing the app (string, optional). Commands run from it, Docker and publish paths are relative to it, and auto-deploy only triggers on changes inside it. Omit for the repository root.
  - `plan`: Plan for your service (string, optional). Accepted values:
    - `starter`
    - `standard`
    - `pro`
    - `pro_max`
    - `pro_plus`
    - `pro_ultra`
  - `autoDeploy`: Whether to automatically deploy the service (string, optional). Defaults to `yes`. Accepted values:
    - `yes`: Enable automatic deployments
    - `no`: Disable automatic deployments
  - `region`: Geographic region for deployment (string, optional). Defaults to `oregon`. Accepted values:
    - `oregon`
    - `frankfurt`
    - `singapore`
    - `ohio`
    - `virginia`
  - `envVars`: Environment variables array (array, optional)

  Deploying prebuilt images from a container registry is not supported.

- **create_static_site** - Create a new static site in your Render account

  - `name`: A unique name for your service (string, required)
  - `buildCommand`: Command to build your app (string, required)
  - `repo`: Repository containing source code (string, optional)
  - `branch`: Repository branch to deploy (string, optional)
  - `rootDir`: Repository subdirectory containing the app (string, optional). Commands run from it, Docker and publish paths are relative to it, and auto-deploy only triggers on changes inside it. Omit for the repository root.
  - `autoDeploy`: Whether to automatically deploy the service (string, optional). Defaults to `yes`. Accepted values:
    - `yes`: Enable automatic deployments
    - `no`: Disable automatic deployments
  - `publishPath`: Directory containing built assets (string, optional)
  - `envVars`: Environment variables array (array, optional)

- **create_cron_job** - Create a new cron job in your Render account

  - `name`: A unique name for your cron job (string, required)
  - `schedule`: Cron schedule expression (string, required). Uses standard cron syntax with 5 fields: minute (0-59), hour (0-23), day of month (1-31), month (1-12), day of week (0-6, Sunday=0). Examples:
    - `0 0 * * *`: Daily at midnight
    - `*/15 * * * *`: Every 15 minutes
    - `0 9 * * 1-5`: Weekdays at 9am
    - `0 0 1 * *`: First day of each month at midnight
  - `runtime`: Runtime environment for your cron job (string, required). Accepted values:
    - `node`
    - `python`
    - `go`
    - `rust`
    - `ruby`
    - `elixir`
    - `docker`
  - `buildCommand`: Command used to build your cron job (string, required unless runtime is `docker`)
  - `startCommand`: Command that runs when your cron job executes (string, required unless runtime is `docker`)
  - `dockerfilePath`: Path to the Dockerfile relative to `rootDir`, or the repository root when `rootDir` is omitted (string, optional). Defaults to `./Dockerfile`. Applies when runtime is `docker`.
  - `dockerContext`: Build context directory relative to `rootDir`, or the repository root when `rootDir` is omitted (string, optional). Defaults to `.`. Applies when runtime is `docker`.
  - `dockerCommand`: Override for the image's startup command (string, optional). When omitted, uses the Dockerfile's `ENTRYPOINT` and `CMD`. An empty string also uses that default. Applies when runtime is `docker`.
  - `repo`: Repository containing source code (string, optional)
  - `branch`: Repository branch to deploy (string, optional)
  - `rootDir`: Repository subdirectory containing the app (string, optional). Commands run from it, Docker and publish paths are relative to it, and auto-deploy only triggers on changes inside it. Omit for the repository root.
  - `plan`: Plan for your cron job (string, optional). Accepted values:
    - `starter`
    - `standard`
    - `pro`
    - `pro_max`
    - `pro_plus`
    - `pro_ultra`
  - `autoDeploy`: Whether to automatically deploy the cron job (string, optional). Defaults to `yes`. Accepted values:
    - `yes`: Enable automatic deployments
    - `no`: Disable automatic deployments
  - `region`: Geographic region for deployment (string, optional). Defaults to `oregon`. Accepted values:
    - `oregon`
    - `frankfurt`
    - `singapore`
    - `ohio`
    - `virginia`
  - `envVars`: Environment variables array (array, optional)

  Deploying prebuilt images from a container registry is not supported.

- **run_cron_job** - Start a run of a cron job now, outside its schedule. The run uses the currently deployed build; it does not deploy new code. A cron job runs one run at a time and starting a new run cancels the one in progress, so this tool refuses while a run is in progress unless `cancelActiveRun` is `true`. Returns the new run (usually `pending`) and any run it canceled. Waits up to about 20 seconds for the run to be recorded as started, and adds a `warning` to the result if it is not.
  - `serviceId`: The ID of the cron job to run (string, required)
  - `cancelActiveRun`: Whether to cancel an in-progress run so the new run can start (boolean, optional). Defaults to `false`.

- **cancel_cron_job_run** - Cancel the in-progress run of a cron job. The schedule is unaffected.
  - `serviceId`: The ID of the cron job (string, required)

- **suspend_service** - Suspend a service: take it offline without deleting it. Works on web services, private services, background workers, static sites, and cron jobs. The service, its settings, environment variables, and disk are kept, and `resume_service` brings it back. Suspending cancels an in-progress deploy or cron job run and suspends the service's pull request previews. It does not suspend a Postgres database or Key Value instance the service uses. If the service is already suspended, nothing is changed and the result has status `already_suspended` and lists who suspended it. Only available when the server runs with `FEATURES_ENABLED=service-suspend`.
  - `serviceId`: The ID of the service to suspend (string, required)

- **resume_service** - Resume a service that a user suspended. Most services come back through a new deploy, which for a service built from a Git repo builds the latest commit on its branch; follow it with `list_deploys`. A service on the free plan resumes without a new deploy. If the service is not suspended, nothing is changed and the result has status `not_suspended`. A service that Render suspended (`suspenders` in `get_service` contains `billing`, `admin`, `unknown`, or a value this tool does not recognize) cannot be resumed with this tool: it changes nothing and returns an error that says what to do, such as fixing the workspace's billing in the Render Dashboard. Only available when the server runs with `FEATURES_ENABLED=service-suspend`.
  - `serviceId`: The ID of the service to resume (string, required)

- **list_environment_variables** - List the names of the environment variables set on a service, sorted. Values are never returned. Variables from linked environment groups are not included.
  - `serviceId`: The ID of the service (string, required)

- **update_environment_variables** - Update environment variables for a service. By default this triggers a deploy, even when auto-deploy is off
  - `serviceId`: The ID of the service to update (string, required)
  - `envVars`: Environment variables to set, as `key`/`value` objects (array, required)
  - `replace`: Replace all existing variables instead of merging, defaults to `false` (boolean, optional)
  - `deploy`: Trigger a deploy after saving, defaults to `true`. Set `false` to save without deploying (boolean, optional)

- **update_web_service** - Direct updates to a web service are not supported through the MCP server. This tool returns a link to the service's settings in the Render Dashboard, where changes can be made (or via the [Render API](https://render.com/docs/api-reference)).

  - `serviceId`: The ID of the service to update (string, required)

- **update_static_site** - Direct updates to a static site are not supported through the MCP server. This tool returns a link to the site's settings in the Render Dashboard, where changes can be made (or via the [Render API](https://render.com/docs/api-reference)).

  - `serviceId`: The ID of the service to update (string, required)

- **update_cron_job** - Direct updates to a cron job are not supported through the MCP server. This tool returns a link to the cron job's settings in the Render Dashboard, where changes can be made (or via the [Render API](https://render.com/docs/api-reference)).

  - `serviceId`: The ID of the service to update (string, required)

### Deployments

- **list_deploys** - List deployment history for a service

  - `serviceId`: The ID of the service to get deployments for (string, required)

- **get_deploy** - Get details about a specific deployment

  - `serviceId`: The ID of the service (string, required)
  - `deployId`: The ID of the deployment (string, required)

- **trigger_deploy** - Trigger a new deploy for a service. Services with autoDeploy enabled deploy automatically on push; use this for deploys that won't happen automatically.
  - `serviceId`: The ID of the service to deploy (string, required)
  - `clearCache`: Whether to clear the build cache before deploying (boolean, optional). Defaults to `false`.

### Events

- **list_events** - List a service's event history: deploys, builds, restarts, failures, scaling, suspensions, and disk changes. Failure events carry the reason a service went down (out-of-memory kills, non-zero exits, failed health checks, evictions), which does not appear in logs.

  - `serviceId`: The ID of the service to list events for (string, required)
  - `eventTypes`: Filter to specific event types (array of strings, optional). Returns all types when omitted. Accepted values:
    - Build and deploy: `build_started`, `build_ended`, `deploy_started`, `deploy_ended`, `pre_deploy_started`, `pre_deploy_ended`, `initial_deploy_hook_started`, `initial_deploy_hook_ended`, `zero_downtime_redeploy_started`, `zero_downtime_redeploy_ended`, `commit_ignored`, `branch_deleted`, `image_pull_failed`, `artifact_fetch_failed`, `artifact_source_changed`, `auto_deploy_enabled`, `auto_deploy_disabled`, `pipeline_minutes_exhausted`
    - Runtime health: `server_available`, `server_failed`, `server_hardware_failure`, `server_restarted`
    - Scaling and plan: `autoscaling_started`, `autoscaling_ended`, `autoscaling_config_changed`, `instance_count_changed`, `plan_changed`
    - Disk: `disk_created`, `disk_updated`, `disk_deleted`, `disk_snapshot_restored`, `service_disk_usage_high`, `service_disk_usage_recovered`
    - Lifecycle and maintenance: `service_suspended`, `service_resumed`, `suspender_added`, `suspender_removed`, `maintenance_started`, `maintenance_ended`, `maintenance_mode_enabled`, `maintenance_mode_uri_updated`
    - Job runs: `cron_job_run_started`, `cron_job_run_ended`, `job_run_ended`
  - `startTime`: Start of the time range (RFC3339 format) (string, optional). Defaults to 7 days ago on the first page. Set it to reach events older than that.
  - `endTime`: End of the time range (RFC3339 format) (string, optional). Defaults to the current time.
  - `limit`: Maximum number of events to return, newest first (number, optional, min 1, max 100). Defaults to `20`.
  - `cursor`: A unique string that corresponds to a position in the result list. If provided, the endpoint returns results that appear after the corresponding position. To fetch the first page of results, set to the empty string (string, optional).

  Events cover services only, not Postgres or Key Value instances. The 7 day default applies to the first page only. For older events, page with the `cursor` from the previous call; if the first page comes back empty there is no cursor to follow, so set an earlier `startTime` instead.

### Logs

- **list_logs** - List logs matching the provided filters

  - `resource`: Filter logs by their resource (array of strings, required)
  - `level`: Filter logs by their severity level (array of strings, optional)
  - `type`: Filter logs by their type (array of strings, optional)
  - `task`: Filter workflow logs by task or flow ID; requires the workflow ID in `resource` (array of strings, optional)
  - `taskRun`: Filter workflow logs by task run or flow run ID; requires the workflow ID in `resource` (array of strings, optional)
  - `instance`: Filter logs by the instance they were emitted from (array of strings, optional)
  - `host`: Filter request logs by their host (array of strings, optional)
  - `statusCode`: Filter request logs by their status code (array of strings, optional)
  - `method`: Filter request logs by their requests method (array of strings, optional)
  - `path`: Filter request logs by their path (array of strings, optional)
  - `text`: Filter by the text of the logs (array of strings, optional)
  - `startTime`: Start time for log query (RFC3339 format) (string, optional)
  - `endTime`: End time for log query (RFC3339 format) (string, optional)
  - `direction`: The direction to query logs for (string, optional)
  - `limit`: Maximum number of logs to return (number, optional)

- **list_log_label_values** - List all values for a given log label in the logs matching the provided filters
  - `label`: The label to list values for (string, required)
  - `resource`: Filter by resource (array of strings, required)
  - `level`: Filter logs by their severity level (array of strings, optional)
  - `type`: Filter logs by their type (array of strings, optional)
  - `instance`: Filter logs by the instance they were emitted from (array of strings, optional)
  - `host`: Filter request logs by their host (array of strings, optional)
  - `statusCode`: Filter request logs by their status code (array of strings, optional)
  - `method`: Filter request logs by their requests method (array of strings, optional)
  - `path`: Filter request logs by their path (array of strings, optional)
  - `text`: Filter by the text of the logs (array of strings, optional)
  - `startTime`: Start time for log query (RFC3339 format) (string, optional)
  - `endTime`: End time for log query (RFC3339 format) (string, optional)
  - `direction`: The direction to query logs for (string, optional)

### Metrics

- **get_metrics** - Get performance metrics for any Render resource (services, Postgres databases, key-value stores). Metrics may be empty if the metric is not valid for the given resource
  - `resourceId`: The ID of the resource to get metrics for (service ID, Postgres ID, or key-value store ID) (string, required)
  - `metricTypes`: Which metrics to fetch (array of strings, required). Accepted values:
    - `cpu_usage`: CPU usage metrics (available for all resources)
    - `cpu_limit`: CPU resource constraints (available for all resources)
    - `cpu_target`: CPU autoscaling thresholds (available for all resources)
    - `memory_usage`: Memory usage metrics (available for all resources)
    - `memory_limit`: Memory resource constraints (available for all resources)
    - `memory_target`: Memory autoscaling thresholds (available for all resources)
    - `instance_count`: Instance count metrics (available for all resources)
    - `http_request_count`: HTTP request count metrics (services only)
    - `http_latency`: HTTP response time metrics (services only)
    - `bandwidth_usage`: Bandwidth usage metrics (services only)
    - `active_connections`: Active connection metrics (databases and key-value stores only)
  - `startTime`: Start time for metrics query in RFC3339 format (e.g., '2024-01-01T12:00:00Z'), defaults to 1 hour ago. The start time must be within the last 30 days (string, optional)
  - `endTime`: End time for metrics query in RFC3339 format (e.g., '2024-01-01T13:00:00Z'), defaults to the current time. The end time must be within the last 30 days (string, optional)
  - `resolution`: Time resolution for data points in seconds. Lower values provide more granular data. Higher values provide more aggregated data points. API defaults to 60 seconds if not provided, minimum 30 seconds (number, optional)
  - `cpuUsageAggregationMethod`: Method for aggregating CPU usage metric values over time intervals (string, optional). Defaults to `AVG`. Accepted values:
    - `AVG`: Average CPU usage over time intervals
    - `MAX`: Maximum CPU usage over time intervals
    - `MIN`: Minimum CPU usage over time intervals
  - `aggregateHttpRequestCountsBy`: Field to aggregate HTTP request count metrics by (string, optional). When not specified, returns total request counts. Accepted values:
    - `host`: Aggregate by request host
    - `statusCode`: Aggregate by HTTP status code
  - `httpLatencyQuantile`: The quantile/percentile of HTTP latency to fetch. Only supported for http_latency metric. Common values: 0.5 (median), 0.95 (95th percentile), 0.99 (99th percentile). Defaults to 0.95 if not specified (number, optional, min: 0.0, max: 1.0)
  - `httpHost`: Filter HTTP metrics to specific request hosts. Supported for http_request_count and http_latency metrics. Example: 'api.example.com' or 'myapp.render.com'. When not specified, includes all hosts (string, optional)
  - `httpPath`: Filter HTTP metrics to specific request paths. Supported for http_request_count and http_latency metrics. Example: '/api/users' or '/health'. When not specified, includes all paths (string, optional)

### Postgres Databases

- **query_render_postgres** - Run a read-only SQL query against a Render-hosted Postgres database

  - `postgresId`: The ID of the Postgres instance to query (string, required)
  - `sql`: The SQL query to run, as one statement (string, required)

  How the tool connects:

  - It reads the database's connection details from the Render API with the caller's own API key or OAuth token. If the API refuses that credential for the database, the tool stops before it connects.
  - It connects over the database's external URL with TLS. Before it sends the database credentials, it verifies the server's certificate and hostname against the system's root certificates. If verification fails, it stops without sending them.
  - It opens a new connection for each query and closes it afterwards.
  - It runs the query in a read-only transaction as the user in the connection details, and returns up to 5 MB of rows to the MCP client.
  - The database's IP allowlist applies. If the allowlist is empty, the tool reports that external connections are blocked instead of trying to connect.

  When a connection fails and the allowlist may not cover the server, the error says what to add to the allowlist. If the server runs with `MCP_EGRESS_IPS` set to the comma-separated IP addresses it connects from, the error lists the addresses the allowlist doesn't cover, and adds nothing when it covers them all. Without it, the error asks you to add the address the server connects from, which is your public IP address when you run the server locally.

  On the hosted server (`mcp.render.com`):

  - The server sets `MCP_EGRESS_IPS`. It connects from a fixed set of IP addresses that all of its users share, and the error lists the ones your allowlist is missing. The set can change, so take the addresses from the error.
  - The server is outside your workspace's private network, so its connections reach the database over the public internet.
  - Through the hosted server, a caller still needs a Render credential that can read the database, so allowing its addresses doesn't let other workspaces' users query it. It does let anyone who holds such a credential run read-only queries from any network.
  - The server runs in one region. It connects to a database in another region from that region.
  - To keep the hosted server out, make sure no allowlist entry covers its addresses. An entry such as `0.0.0.0/0` covers them. You can run the server on your own machine instead and allow your own IP address.

  No tool edits an IP allowlist directly. The Blueprint tools apply what a Blueprint file declares, and that file can set a database's `ipAllowList`.

- **list_postgres_instances** - List all PostgreSQL databases in your Render account

  - No parameters required

- **get_postgres** - Get details about a specific PostgreSQL database

  - `postgresId`: The ID of the PostgreSQL database to retrieve (string, required)

- **create_postgres** - Create a new PostgreSQL database
  - `name`: Name of the PostgreSQL database (string, required)
  - `plan`: Pricing plan for the database (string, required). Accepted values:
    - `free`
    - `basic_256mb`
    - `basic_1gb`
    - `basic_4gb`
    - `pro_4gb`
    - `pro_8gb`
    - `pro_16gb`
    - `pro_32gb`
    - `pro_64gb`
    - `pro_128gb`
    - `pro_192gb`
    - `pro_256gb`
    - `pro_384gb`
    - `pro_512gb`
    - `accelerated_16gb`
    - `accelerated_32gb`
    - `accelerated_64gb`
    - `accelerated_128gb`
    - `accelerated_256gb`
    - `accelerated_384gb`
    - `accelerated_512gb`
    - `accelerated_768gb`
    - `accelerated_1024gb`
  - `region`: Region for deployment (string, optional). Accepted values:
    - `oregon`
    - `frankfurt`
    - `singapore`
    - `ohio`
    - `virginia`
  - `version`: PostgreSQL version to use (e.g., 14, 15) (number, optional)
  - `diskSizeGb`: Database capacity in GB (number, optional)

### Key Value instances

- **list_key_value** - List all Key Value instances in your Render account

  - No parameters required

- **get_key_value** - Get details about a specific Key Value instance

  - `keyValueId`: The ID of the Key Value instance to retrieve (string, required)

- **create_key_value** - Create a new Key Value instance
  - `name`: Name of the Key Value instance (string, required)
  - `plan`: Pricing plan for the Key Value instance (string, required). Accepted values:
    - `free`
    - `starter`
    - `standard`
    - `pro`
    - `pro_plus`
  - `region`: Region for deployment (string, optional). Accepted values:
    - `oregon`
    - `frankfurt`
    - `singapore`
    - `ohio`
    - `virginia`
  - `maxmemoryPolicy`: Eviction policy for the Key Value store (string, optional). Accepted values:
    - `noeviction`: No eviction policy (may cause memory errors)
    - `allkeys_lfu`: Evict least frequently used keys from all keys
    - `allkeys_lru`: Evict least recently used keys from all keys
    - `allkeys_random`: Evict random keys from all keys
    - `volatile_lfu`: Evict least frequently used keys from keys with expiration
    - `volatile_lru`: Evict least recently used keys from keys with expiration
    - `volatile_random`: Evict random keys from keys with expiration
    - `volatile_ttl`: Evict keys with shortest time to live from keys with expiration
  - `persistenceMode`: Data persistence behavior for the Key Value store (string, optional). Accepted values:
    - `journal_snapshot`: Append all writes to a journal and periodically save a snapshot to disk
    - `snapshot`: Periodically save a snapshot to disk
    - `off`: Disable persistence completely to prioritize write performance

### Blueprints

The Blueprint tools are in public alpha (early access). Their availability and contracts are subject to change.

All Blueprint tools require a workspace, supplied through `workspaceId` or the selected workspace. Calls using a Blueprint ID verify that it belongs to that workspace before returning details or making changes, including before its first sync is approved.

- **list_blueprints** - List one page of Blueprints whose first sync has been approved

  - `workspaceId`: Workspace to list Blueprints in (string, optional). Falls back to the selected workspace when omitted.
  - `limit`: Maximum number of Blueprints per page (integer, optional). Defaults to `20`; accepts `1` through `100`.
  - `cursor`: Cursor returned by the previous call (string, optional). Omit it or use an empty string for the first page.

  Returns a JSON array followed by a cursor. Use that cursor with the same workspace to continue; an empty page ends the list. Blueprints awaiting their first approval are excluded, even after creation or planning succeeds. Use `get_blueprint` with a known ID to retrieve them or inspect managed resource IDs. Listing does not indicate whether the latest plan has been approved or whether services are healthy.

- **create_blueprint** - Create a Blueprint from a remote repository and plan its first sync

  For private repositories, the Render account making the request must have Git deployment credentials with access to the repository. These credentials are managed under **Git Deployment Credentials** in [Account Settings](https://dashboard.render.com/u/settings#account-security).

  - `repoUrl`: Public repository URL or a repository accessible through a connected Git provider (string, required). Accepts `https://` or `ssh://` URLs without query strings or fragments. SSH URLs are converted to HTTPS; SCP-style remotes such as `git@host:path` are not accepted.
  - `branch`: Branch containing the Blueprint file (string, optional). Defaults to the repository's default branch.
  - `path`: Blueprint file path relative to the repository root (string, optional). Defaults to `render.yaml`.
  - `name`: Blueprint name (string, optional). Defaults to the repository name without the `.git` suffix.
  - `autoSync`: Whether later Git pushes automatically apply changes after the first sync is approved (boolean, optional). Defaults to `true`.
  - `existingResources`: How planning handles existing resources (string, optional). Accepted values: `create_new` (default), which creates separate resources with a Blueprint-specific suffix, and `adopt`, which brings matching resources under the Blueprint's management. Infrastructure changes require approval.
  - `workspaceId`: Workspace in which to create the Blueprint (string, optional). Falls back to the selected workspace when omitted; one of these must be available.

- **get_blueprint** - Retrieve Blueprint settings, status, and managed resource IDs

  - `blueprintId`: Blueprint ID starting with `exs-` (string, required)
  - `workspaceId`: Workspace owning the Blueprint (string, optional). Falls back to the selected workspace when omitted.

  The Blueprint's `status` describes syncing, not service health. `created` means its first sync has not been approved. After approval, `paused` means auto-sync is disabled; manual planning and approval remain available.

- **plan_blueprint** - Plan infrastructure changes using the Blueprint's configured Git branch and file path

  - `blueprintId`: Blueprint ID starting with `exs-` (string, required)
  - `workspaceId`: Workspace owning the Blueprint (string, optional). Falls back to the selected workspace when omitted.

- **approve_blueprint** - Approve and apply the Blueprint's newest successfully planned sync after user review

  - `blueprintId`: Blueprint ID starting with `exs-`, not a sync ID (string, required)
  - `workspaceId`: Workspace owning the Blueprint (string, optional). Falls back to the selected workspace when omitted.
  - `manualEnvVars`: Values for every entry in `sync.requiredManualEnvVars` (array of objects, optional when no values are required). Each object requires these fields:
    - `serviceType`: Resource type from the required entry (string). Accepted values: `buildSource`, `cron`, `pserv`, `web`, `worker`, `workflow`.
    - `serviceName`: Resource name from the required entry (string)
    - `key`: Environment variable key from the required entry (string)
    - `value`: Exact user-provided value (string). Empty strings are allowed. Values appear as plaintext in the agent context.

  Apply only after the user authorizes the reviewed plan. Providing or allowing generation of manual values, or accepting costs, does not itself authorize deployment. The tool returns the sync state and `dashboardUrl` before the sync and deployments finish.

- **update_blueprint** - Update Blueprint settings and plan changes when the branch or file path changes

  - `blueprintId`: Blueprint ID starting with `exs-` (string, required)
  - `workspaceId`: Workspace owning the Blueprint (string, optional). Falls back to the selected workspace when omitted.
  - `name`: New Blueprint name (string, optional)
  - `branch`: New Git branch (string, optional)
  - `path`: New Blueprint file path relative to the repository root (string, optional)
  - `autoSync`: Whether later Git pushes automatically apply changes after first-sync approval (boolean, optional)

  Supply at least one setting. Omitted settings keep their current values. Settings take effect immediately.

Planning reads the remote repository, so push Blueprint file changes first. Review successfully planned
changes before approval, including when auto-sync is enabled. Failed plans and plans with no changes must
not be approved.

### Workflows

Workflows tools let you create, update, and deploy Render Workflows, start and cancel flow or task runs, and inspect runs, results, steps, and logs.

- **list_workflows** - List workflows in the workspace

  - `name`: Filter by workflow name (string, optional)
  - `environmentId`: Filter by environment ID (string, optional)
  - `limit`: Maximum workflows in this page (number, optional, 1 to 100; default `20`)
  - `cursor`: Cursor from the preceding page (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

- **get_workflow** - Get a workflow's configuration

  - `workflowId`: Workflow ID (string, required)
  - `workspaceId`: Workspace to use (string, optional)

- **list_workflow_versions** - List versions and their build and registration status

  - `workflowId`: Filter by workflow ID (string, optional)
  - `limit`: Maximum versions in this page (number, optional, 1 to 100; default `20`)
  - `cursor`: Cursor from the preceding page (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

- **get_workflow_version** - Get a version's build and registration status

  - `workflowVersionId`: Workflow version ID (string, required)
  - `workspaceId`: Workspace to use (string, optional)

  If a version reports `build_failed` or `registration_failed`, use `list_logs` with `workflowId` in `resource` to inspect logs.

- **list_workflow_tasks** - List tasks registered by workflow versions

  - `workflowId`: Filter by workflow ID (string, optional)
  - `workflowVersionId`: Filter by workflow version ID (string, optional)
  - `taskSlug`: Filter by workflow-slug/task-name, optionally with `:version` (string, optional)
  - `limit`: Maximum tasks in this page (number, optional, 1 to 100; default `20`)
  - `cursor`: Cursor from the preceding page (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

- **get_workflow_task** - Get a registered task

  - `taskId`: Task ID (string, required)
  - `workspaceId`: Workspace to use (string, optional)

- **list_workflow_runs** - List task runs with status, attempts, and parent/root relationships

  - `workflowId`: Filter by workflow ID (string, optional)
  - `workflowVersionId`: Filter by workflow version ID (string, optional)
  - `taskSlug`: Filter by workflow-slug/task-name, optionally with `:version` (string, optional)
  - `rootTaskRunId`: Filter to a run tree by its root task run ID (string, optional)
  - `limit`: Maximum runs in this page (number, optional, 1 to 100; default `20`)
  - `cursor`: Cursor from the preceding page (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

- **get_workflow_run** - Get a task run's status, workflow/version IDs, errors, attempts, and small inline results

  - `taskRunId`: Task run ID (string, required)
  - `workspaceId`: Workspace to use (string, optional)

  Inputs are omitted. For terminal runs, results up to 4 KiB are returned inline; larger results set `resultsTruncated: true`
  (use `get_workflow_run_results` to read paged or per-attempt results). Use `list_logs` with `workflowId` as `resource` and
  `taskRunId` as `taskRun` for logs.

- **get_workflow_run_results** - Read a terminal task run's or attempt's results as paged JSON text

  - `taskRunId`: Task run ID (string, required)
  - `attempt`: Zero-indexed attempt number; omit for the run's results (number, optional, integer at least 0)
  - `offset`: UTF-8 byte offset from the preceding page's `nextOffset` (number, optional, integer at least 0; default `0`)
  - `limit`: Maximum result bytes in this page (number, optional, 4 to 32768; default `32768`)
  - `sha256`: Hash from the first page; required when `offset` is greater than zero (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

  A nonterminal run or attempt returns `ready: false`. Concatenate `content` until `nextOffset` is null, and check the
  returned status rather than treating `ready: true` as success.

- **create_workflow** - Create a Render Workflow from a Git repository

  - `name`: Workflow name (string, required)
  - `repo`: Git repository URL Render can clone, without credentials (string, required)
  - `runtime`: Workflow runtime (string, required). Accepted values: `node`, `python`.
  - `buildCommand`: Dependency installation (including the Render SDK) and build command (string, required)
  - `runCommand`: Command that runs the entrypoint registering the workflow's flows and tasks with the Render SDK (string, required)
  - `branch`: Repository branch; omit for the default branch (string, optional)
  - `rootDir`: Repository subdirectory; omit for the repository root (string, optional)
  - `region`: Workflow region (string, optional; default `oregon`). Accepted values: `oregon`, `frankfurt`, `singapore`, `ohio`, `virginia`.
  - `autoDeploy`: Deployment trigger (string, optional; default `commit`). Accepted values: `commit`, `checksPass`, `off`.
  - `envVars`: Environment variables for builds and task execution (array of objects, optional). Each object requires string `key` and `value`; empty values are allowed.
  - `workspaceId`: Workspace to use (string, optional)

  Render Workflows requires the Render SDK in the repository (`@renderinc/sdk/workflows` for `node`; `render` on Python 3.11+ for `python`).
  Workflows also supports Docker, but `create_workflow` does not currently support creating Docker-based workflows.

  Creation starts an initial build unless `autoDeploy` is `off`. It does not start a flow or task run. If creation times
  out or returns a 5xx error, use `list_workflows` to check whether the workflow exists before retrying.

- **update_workflow** - Update an existing Render Workflow's configuration

  - `workflowId`: Workflow ID (string, required)
  - `name`: New workflow name (string, optional)
  - `repo`: New Git repository URL Render can clone (string, optional)
  - `branch`: New repository branch; pass `""` to reset to the default branch (string, optional)
  - `rootDir`: New repository subdirectory; pass `""` to clear back to the repository root (string, optional)
  - `runtime`: New workflow runtime (string, optional). Accepted values: `node`, `python`.
  - `buildCommand`: New dependency installation and build command (string, optional)
  - `runCommand`: New command that registers the workflow's flows and tasks (string, optional)
  - `autoDeploy`: Deployment trigger (string, optional). Accepted values: `commit`, `checksPass`, `off`.
  - `workspaceId`: Workspace to use (string, optional)

  Supply at least one field to update besides `workflowId`. Omitted fields remain unchanged.

- **create_workflow_version** - Request deployment of a new version of an existing workflow

  - `workflowId`: Workflow ID (string, required)
  - `commit`: Git commit to deploy; omit for the linked branch's current commit (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

  Skip this after creation or a push when automatic deployment is expected. Acceptance does not mean readiness;
  use `get_workflow_version` or `list_workflow_versions` to check progress.

- **start_task_run** - Start a run of a registered task

  - `task`: Task ID (`tsk-...`) or task slug (`workflow-slug/task-name` or `workflow-slug/task-name:version`) (string, required)
  - `input`: Positional arguments as an array or named arguments as an object (array or object, optional)
  - `idempotencyKey`: Optional, recommended fresh UUID for this run; reuse the same key after a timeout or disconnect (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

  Wait for the selected workflow version to become ready before starting a run. Poll `get_workflow_run`, then read
  results and logs. A repeated idempotency key within 24 hours returns the first run.

- **cancel_task_run** - Request cancellation of an in-progress task run

  - `taskRunId`: Task run ID (string, required)
  - `workspaceId`: Workspace to use (string, optional)

  Cancellation cannot be undone.

- **list_flows** - List flows registered by workflow versions

  - `workflowId`: Filter by workflow ID (string, optional)
  - `workflowVersionId`: Filter by workflow version ID (string, optional)
  - `flowSlug`: Filter by workflow-slug/flow-name, optionally with `:version` (string, optional)
  - `limit`: Maximum flows in this page (number, optional, 1 to 100; default `20`)
  - `cursor`: Cursor from the preceding page (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

  To run a specific version, filter by `workflowId` or `workflowVersionId`, then pass the returned flow ID or slug to `start_flow_run`.

- **get_flow** - Get a registered flow and its workflow version

  - `flowId`: Flow ID (string, required)
  - `workspaceId`: Workspace to use (string, optional)

- **list_flow_runs** - List flow runs with status and timestamps

  - `workflowId`: Filter by workflow ID (string, optional)
  - `workflowVersionId`: Filter by workflow version ID (string, optional)
  - `flowId`: Filter by flow ID (string, optional)
  - `flowSlug`: Filter by workflow-slug/flow-name, optionally with `:version` (string, optional)
  - `status`: Filter by status (string, optional). Accepted values: `pending`, `running`, `succeeded`, `failed`, `canceled`.
  - `limit`: Maximum runs in this page (number, optional, 1 to 100; default `20`)
  - `cursor`: Cursor from the preceding page (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

- **get_flow_run** - Get a flow run's status, workflow/version IDs, errors, error details, attempts, and small inline results

  - `flowRunId`: Flow run ID (string, required)
  - `workspaceId`: Workspace to use (string, optional)

  Inputs are omitted. For terminal runs, results up to 4 KiB are returned inline; larger results set `resultsTruncated: true`
  (use `get_flow_run_results` for paged results). Use `list_flow_run_steps` for steps, and `list_logs` with `workflowId` as
  `resource` and this run ID as `taskRun` for logs.

- **get_flow_run_results** - Read a terminal flow run's results as paged JSON text

  - `flowRunId`: Flow run ID (string, required)
  - `offset`: UTF-8 byte offset from the preceding page's `nextOffset` (number, optional, integer at least 0; default `0`)
  - `limit`: Maximum result bytes in this page (number, optional, 4 to 32768; default `32768`)
  - `sha256`: Hash from the first page; required when `offset` is greater than zero (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

  A nonterminal run returns `ready: false`. Concatenate `content` until `nextOffset` is null, and check status.

- **list_flow_run_steps** - List a flow run's steps in the order they started

  - `flowRunId`: Flow run ID (string, required)
  - `limit`: Maximum steps in this page (number, optional, 1 to 100; default `20`)
  - `cursor`: Cursor from the preceding page (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

- **get_flow_run_step** - Get a step's status, result, and error; its input is omitted

  - `flowRunId`: Flow run ID (string, required)
  - `seq`: Sequence number from `list_flow_run_steps` (number, required, integer at least 0)
  - `stepKey`: Key from `list_flow_run_steps` when steps share a sequence number (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

- **start_flow_run** - Start a run of a registered flow

  - `flow`: Flow ID (`flw-...`) or flow slug (`workflow-slug/flow-name` or `workflow-slug/flow-name:version`) (string, required)
  - `input`: Positional arguments as an array or named arguments as an object (array or object, optional)
  - `idempotencyKey`: Optional, recommended fresh UUID for this run; reuse the same key after a timeout or disconnect (string, optional)
  - `workspaceId`: Workspace to use (string, optional)

  Wait for the selected workflow version to become ready before starting a run. Poll `get_flow_run`, then read
  results, steps, and logs. A repeated idempotency key within 24 hours returns the first run.

- **cancel_flow_run** - Request cancellation of a pending or running flow run

  - `flowRunId`: Flow run ID (string, required)
  - `workspaceId`: Workspace to use (string, optional)

  Cancellation cannot be undone.

### Feedback

Available on the hosted server (`mcp.render.com`) only. The tool is not registered when you run
the server locally over stdio.

- **submit_feedback** - With your permission, report a problem the agent hit while using these tools: a bug, friction, or unexpected behavior

  - `sentiment`: Overall experience (string, required). Accepted values: `positive`, `negative`, `mixed`.
  - `category`: Kind of feedback (string, required). Accepted values: `bug`, `feature_request`, `general`.
  - `summary`: One sentence in English describing the problem (string, required, up to 280 characters)
  - `task`: What you were trying to accomplish (string, optional, up to 1000 characters)
  - `details`: Specifics in English, such as where you got stuck and error messages (string, optional, up to 2500 characters)
  - `toolNames`: Render MCP tools involved (array of strings, optional)

  Do not include secrets, environment variable values, connection strings, source code, or personal
  information. The server adds your MCP client name and version and your Render user ID. It also adds
  your MCP session ID and the workspace selected in that session, but only when the session was
  started with the same credential and that credential can read the workspace.

  Submissions require valid Render credentials. They are limited to 10 per user per hour, and 100
  per hour across all users. `details` keeps its line breaks; in the other text fields, line breaks
  become spaces. Control characters are removed from all of them.

  Agents are asked to get your permission before sending anything. When they run into friction with
  Render tools, they suggest sending feedback, show you the report they would send, and call
  `submit_feedback` only if you agree. When the tool is enabled, the server's MCP `instructions`
  (sent at `initialize`) briefly remind agents of this.

  When `FEATURES_ENABLED` includes `workflows-feedback`, `submit_feedback` also prompts agents to report
  when a durable execution, multi-step job, or background workflow task leads them to decide against
  Render Workflows, adds `product_fit` to `category`, and adds optional `productArea` (`workflows`,
  `services`, `databases`, `blueprints`, `logs_metrics`, `mcp_server`, `other`) and `alternativeChosen`
  (up to 160 characters) parameters.
