#!/usr/bin/env bash
# Preserve settings from the explicit installation's remote Terraform state.
# Source this file after setting PROJECT, REGION, TF and GCLOUD.
inherit_runtime_setting() {
  local variable=$1 field=$2 value
  [[ -z "${!variable+x}" ]] || return 0
  value=$(jq -r --arg field "$field" '.[$field] | if . == null then empty elif type == "array" or type == "object" then tojson elif type == "boolean" then (if . then "1" else "0" end) else tostring end' <<< "$runtime_settings")
  if [[ -n "$value" || "$variable" == OPERATOR_MEMBER ]]; then
    printf -v "$variable" '%s' "$value"
    export "$variable"
  fi
}

# The foundation owns the actual queue. Recover legacy state without logging it.
foundation_queue_name() {
  local state
  state=$("$TF" -chdir=terraform/foundation show -json) || return 1
  jq -er 'if type=="object" then [ .values.root_module.resources[]? | select(.type=="google_cloud_tasks_queue" and .name=="reconcile") | .values.name ][0] // "" else error("invalid foundation state") end' <<< "$state"
}

select_reconcile_queue() {
  local existing_queue prior requested
  existing_queue=$(foundation_queue_name) || return 1
  requested=${SPOTCI_RECONCILE_QUEUE_NAME:-}
  if [[ -n "$existing_queue" ]]; then
    if [[ -n "$requested" && "$requested" != "$existing_queue" ]]; then
      echo 'The active foundation queue differs from the requested name; archive the idle installation before rotating it.' >&2
      return 1
    fi
    requested=$existing_queue
  elif [[ ${REUSE_FOUNDATION:-0} == 1 ]]; then
    echo 'The existing foundation has no reconciliation queue; restore it first.' >&2
    return 1
  elif [[ -z "$requested" ]]; then
    # Cloud Tasks reserves a deleted queue name. An archived installation
    # receives a fresh queue identity; first-time installs keep the default.
    if prior=$("$GCLOUD" storage cat "gs://$PROJECT-spotci-tfstate/releases/healthy.json" --project="$PROJECT" 2>/dev/null); then
      jq -e --arg project "$PROJECT" --arg region "$REGION" '.installation_settings | type=="object" and .project==$project and .region==$region' <<< "$prior" >/dev/null || {
        echo 'Saved installation settings do not match the explicit project and region.' >&2
        return 1
      }
      requested="spotci-reconcile-$(date -u +%Y%m%d%H%M%S)-$RANDOM"
    else
      requested=spotci-reconcile
    fi
  fi
  [[ "$requested" =~ ^spotci-reconcile(-[a-z0-9][a-z0-9-]{0,40})?$ ]] || { echo 'Invalid reconciliation queue name.' >&2; return 1; }
  SPOTCI_RECONCILE_QUEUE_NAME=$requested
  export SPOTCI_RECONCILE_QUEUE_NAME
}

load_runtime_settings() {
  local outputs legacy healthy_manifest
  outputs=$("$TF" -chdir=terraform/runtime output -json)
  runtime_settings=$(jq -c '.installation_settings.value // {}' <<< "$outputs")
  if [[ "$runtime_settings" == '{}' ]]; then
    # C1–C4 state predates the settings output. Derive only settings actually
    # present in that installation's state, without printing the state.
    legacy=$("$TF" -chdir=terraform/runtime show -json)
    runtime_settings=$(jq -c '
      def resources: .values.root_module.resources // [];
      def res($type; $name): [resources[] | select(.type == $type and .name == $name) | .values][0] // {};
      def vars($values): [$values.template[0].containers[0].env[]? | select(.value | type == "string") | {key:.name,value:.value}] | from_entries;
      def user_list($raw): ($raw // "") | split(",") | map(select(length>0) | "user:"+.);
      ([resources[] | select(.type=="google_cloud_run_v2_service" and .name=="controller" and .index=="controller") | .values][0] // {}) as $control |
      if $control == {} then {} else
        vars($control) as $env |
        res("google_cloud_run_v2_service";"mcp") as $mcp |
        res("google_iap_web_cloud_run_service_iam_member";"console_viewer").member as $viewer |
        res("google_iap_web_cloud_run_service_iam_member";"console_operator").member as $primary |
        user_list($env.SPOTCI_OPERATOR_EMAIL) as $operators |
        ($primary // (if $viewer != null and ($operators | index($viewer)) != null then $viewer else ($operators[0] // "") end)) as $operator |
        ([resources[] | select(.type=="google_iap_web_cloud_run_service_iam_member" and .name=="additional_console_users") | .values.member] + user_list(vars($mcp).MCP_ALLOWED_EMAIL) | unique) as $additional |
        {
          project:$env.PROJECT_ID, region:$env.REGION,
          reconcile_queue_name:($env.TASK_QUEUE // "spotci-reconcile"),
          zone:res("google_compute_region_instance_group_manager";"worker").distribution_policy_zones[0],
          secondary_region:($env.SPOTCI_SECONDARY_REGION // ""),
          secondary_zone:(res("google_compute_region_instance_group_manager";"secondary_worker").distribution_policy_zones[0] // ""),
          primary_region_limit:($env.SPOTCI_PRIMARY_REGION_LIMIT // 0),
          secondary_region_limit:($env.SPOTCI_SECONDARY_REGION_LIMIT // 0),
          github_org:$env.GITHUB_ORG, github_repository:$env.GITHUB_REPOSITORY,
          github_app_id:$env.GITHUB_APP_ID, github_installation_id:$env.GITHUB_INSTALLATION_ID,
          github_runner_group_id:$env.GITHUB_RUNNER_GROUP_ID, viewer_member:$viewer,
          operator_member:$operator, additional_operator_members:($operators - [$operator]),
          additional_viewer_members:($additional - $operators - [$viewer]),
          max_capacity:$env.SPOTCI_MAX_CAPACITY,
          machine_type:($env.SPOTCI_DEFAULT_SIZE // res("google_compute_instance_template";"worker").machine_type),
          prewarm_budget_micros:$env.SPOTCI_PREWARM_BUDGET_MICROS,
          prewarm_minutes:$env.SPOTCI_PREWARM_MINUTES,
          size_rates:($env.SPOTCI_SIZE_RATES // "{}" | fromjson),
          container_config:($env.SPOTCI_CONTAINER_CONFIG // "{}"),
          container_host_image:(res("google_compute_instance_template";"container_host").disk[0].source_image // ""),
          container_host_image_id:($env.SPOTCI_CONTAINER_HOST_IMAGE_ID // ""),
          enable_remote_mcp:($mcp != {})
        }
      end' <<< "$legacy")
  fi
  if [[ "$runtime_settings" == '{}' ]]; then
    # Reinstalling after an archive uninstall can reuse the last healthy
    # installation's explicitly retained settings.
    if healthy_manifest=$("$GCLOUD" storage cat "gs://$PROJECT-spotci-tfstate/releases/healthy.json" --project="$PROJECT" 2>/dev/null); then
      runtime_settings=$(jq -c '.installation_settings // {}' <<< "$healthy_manifest")
    fi
  fi
  jq -e --arg project "$PROJECT" --arg region "$REGION" '
    type=="object" and ((.project // $project)==$project) and ((.region // $region)==$region)
  ' <<< "$runtime_settings" >/dev/null || { echo 'Saved installation settings do not match the explicit project and region.' >&2; return 1; }
  inherit_runtime_settings
}

inherit_runtime_settings() {
  inherit_runtime_setting SPOTCI_RECONCILE_QUEUE_NAME reconcile_queue_name
  inherit_runtime_setting ZONE zone
  inherit_runtime_setting SECONDARY_REGION secondary_region
  inherit_runtime_setting SECONDARY_ZONE secondary_zone
  inherit_runtime_setting PRIMARY_REGION_LIMIT primary_region_limit
  inherit_runtime_setting SECONDARY_REGION_LIMIT secondary_region_limit
  inherit_runtime_setting GITHUB_ORG github_org
  inherit_runtime_setting GITHUB_REPOSITORY github_repository
  inherit_runtime_setting GITHUB_APP_ID github_app_id
  inherit_runtime_setting GITHUB_INSTALLATION_ID github_installation_id
  inherit_runtime_setting GITHUB_RUNNER_GROUP_ID github_runner_group_id
  inherit_runtime_setting VIEWER_MEMBER viewer_member
  inherit_runtime_setting OPERATOR_MEMBER operator_member
  inherit_runtime_setting ADDITIONAL_OPERATOR_MEMBERS additional_operator_members
  inherit_runtime_setting ADDITIONAL_VIEWER_MEMBERS additional_viewer_members
  inherit_runtime_setting MAX_CAPACITY max_capacity
  inherit_runtime_setting MACHINE_TYPE machine_type
  inherit_runtime_setting SPOTCI_PREWARM_BUDGET_MICROS prewarm_budget_micros
  inherit_runtime_setting SPOTCI_PREWARM_MINUTES prewarm_minutes
  inherit_runtime_setting SPOTCI_SIZE_RATES size_rates
  inherit_runtime_setting SPOTCI_CONTAINER_CONFIG container_config
  inherit_runtime_setting SPOTCI_CONTAINER_HOST_IMAGE container_host_image
  inherit_runtime_setting SPOTCI_CONTAINER_HOST_IMAGE_ID container_host_image_id
  inherit_runtime_setting ENABLE_REMOTE_MCP enable_remote_mcp
}

# Keep option handling identical for install, upgrade, rollback, and destroy.
append_runtime_options() {
  local size_rates=${SPOTCI_SIZE_RATES:-'{}'}
  local container_config=${SPOTCI_CONTAINER_CONFIG:-'{}'}
  runtime_args+=(
    -var="reconcile_queue_name=${SPOTCI_RECONCILE_QUEUE_NAME:-spotci-reconcile}"
    -var="operator_member=${OPERATOR_MEMBER:-}"
    -var="additional_operator_members=${ADDITIONAL_OPERATOR_MEMBERS:-[]}"
    -var="additional_viewer_members=${ADDITIONAL_VIEWER_MEMBERS:-[]}"
    -var="max_capacity=${MAX_CAPACITY:-2}"
    -var="secondary_region=${SECONDARY_REGION:-}"
    -var="secondary_zone=${SECONDARY_ZONE:-}"
    -var="primary_region_limit=${PRIMARY_REGION_LIMIT:-0}"
    -var="secondary_region_limit=${SECONDARY_REGION_LIMIT:-0}"
    -var="machine_type=${MACHINE_TYPE:-e2-standard-2}"
    -var="prewarm_budget_micros=${SPOTCI_PREWARM_BUDGET_MICROS:-0}"
    -var="prewarm_minutes=${SPOTCI_PREWARM_MINUTES:-5}"
    -var="size_rates=$size_rates"
    -var="container_config=$container_config"
    -var="container_host_image=${SPOTCI_CONTAINER_HOST_IMAGE:-}"
    -var="container_host_image_id=${SPOTCI_CONTAINER_HOST_IMAGE_ID:-}"
  )
}


build_runtime_args() {
  runtime_args=(-var="project=$PROJECT" -var="region=$REGION" -var="zone=$ZONE"
    -var="github_org=$GITHUB_ORG" -var="github_repository=$GITHUB_REPOSITORY"
    -var="github_app_id=$GITHUB_APP_ID" -var="github_installation_id=$GITHUB_INSTALLATION_ID"
    -var="github_runner_group_id=$GITHUB_RUNNER_GROUP_ID" -var="viewer_member=$VIEWER_MEMBER")
  append_runtime_options
}
restore_runtime_settings() {
  # Called only in the rollback subshell. Explicit current-attempt overrides
  # must not replace the configuration of the previous healthy deployment.
  unset ZONE SECONDARY_REGION SECONDARY_ZONE PRIMARY_REGION_LIMIT SECONDARY_REGION_LIMIT GITHUB_ORG GITHUB_REPOSITORY GITHUB_APP_ID GITHUB_INSTALLATION_ID     GITHUB_RUNNER_GROUP_ID VIEWER_MEMBER OPERATOR_MEMBER ADDITIONAL_OPERATOR_MEMBERS     ADDITIONAL_VIEWER_MEMBERS MAX_CAPACITY MACHINE_TYPE SPOTCI_PREWARM_BUDGET_MICROS     SPOTCI_PREWARM_MINUTES SPOTCI_SIZE_RATES SPOTCI_CONTAINER_CONFIG SPOTCI_CONTAINER_HOST_IMAGE SPOTCI_CONTAINER_HOST_IMAGE_ID ENABLE_REMOTE_MCP
  inherit_runtime_settings
}
