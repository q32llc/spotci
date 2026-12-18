terraform {
  required_version = ">= 1.8"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 8.10.0"
    }
  }
  backend "gcs" {}
}

variable "project" { type = string }
variable "region" { type = string }
variable "reconcile_queue_name" {
  description = "Installation-owned Cloud Tasks reconciliation queue name."
  type        = string
  default     = "spotci-reconcile"
  validation {
    condition     = can(regex("^spotci-reconcile(-[a-z0-9][a-z0-9-]{0,40})?$", var.reconcile_queue_name))
    error_message = "Queue name must be spotci-reconcile or have a lowercase alphanumeric suffix."
  }
}

variable "zone" { type = string }
variable "service_image" { type = string }
variable "runner_image" { type = string }
variable "github_org" { type = string }
variable "github_repository" { type = string }
variable "github_app_id" { type = string }
variable "github_installation_id" { type = string }
variable "github_runner_group_id" { type = string }
variable "viewer_member" { type = string }
variable "container_config" {
  type    = string
  default = ""
}
variable "operator_member" {
  type    = string
  default = ""
  validation {
    condition     = var.operator_member == "" || startswith(var.operator_member, "user:")
    error_message = "Specify an explicit Google user for the operator."
  }
}
variable "additional_operator_members" {
  type    = set(string)
  default = []
  validation {
    condition     = alltrue([for m in var.additional_operator_members : startswith(m, "user:") && length(trimprefix(m, "user:")) > 0 && !strcontains(m, ",")])
    error_message = "Specify explicit Google user accounts for additional operators."
  }
}
variable "additional_viewer_members" {
  type    = set(string)
  default = []
  validation {
    condition     = alltrue([for m in var.additional_viewer_members : startswith(m, "user:") && length(trimprefix(m, "user:")) > 0 && !strcontains(m, ",")])
    error_message = "Specify explicit Google user accounts for additional viewers."
  }
}
variable "max_capacity" {
  type    = number
  default = 2
  validation {
    condition     = var.max_capacity >= 1 && var.max_capacity <= 20 && floor(var.max_capacity) == var.max_capacity
    error_message = "Set a bounded integer capacity limit from 1 to 20."
  }
}
variable "enable_iap" {
  type    = bool
  default = true
}
variable "enable_remote_mcp" {
  type    = bool
  default = false
}
variable "machine_type" {
  type    = string
  default = "e2-standard-2"
  validation {
    condition     = contains(["e2-highcpu-2", "e2-standard-2", "e2-standard-4", "e2-standard-8", "e2-standard-16"], var.machine_type)
    error_message = "Choose a supported immutable E2 worker shape."
  }
}
variable "prewarm_budget_micros" {
  description = "Monthly speculative USD allowance, in micro-USD. Zero disables prewarming."
  type        = number
  default     = 0
  validation {
    condition     = var.prewarm_budget_micros >= 0 && floor(var.prewarm_budget_micros) == var.prewarm_budget_micros && var.prewarm_budget_micros <= 9223372036854775807
    error_message = "Set a nonnegative integer micro-USD budget."
  }
}
variable "prewarm_minutes" {
  description = "Maximum recurring-burst warm window in minutes."
  type        = number
  default     = 5
  validation {
    condition     = var.prewarm_minutes >= 0 && var.prewarm_minutes <= 30 && floor(var.prewarm_minutes) == var.prewarm_minutes
    error_message = "Set an integer warm window from 0 to 30 minutes."
  }
}
variable "size_rates" {
  description = "Optional verified estimated per-shape total hourly cost overrides in micro-USD. Zero marks an unknown rate."
  type        = map(number)
  default     = {}
  validation {
    condition     = alltrue([for size, rate in var.size_rates : contains(["e2-highcpu-2", "e2-standard-2", "e2-standard-4", "e2-standard-8", "e2-standard-16"], size) && rate >= 0 && floor(rate) == rate && rate <= 9223372036854775807 / 3600])
    error_message = "Provide supported shape names and nonnegative bounded integer micro-USD/hour rates."
  }
}
provider "google" {
  project = var.project
  region  = var.region
}
data "google_project" "target" { project_id = var.project }
locals {
  operator_emails        = join(",", sort([for m in setunion(var.additional_operator_members, var.operator_member == "" ? toset([]) : toset([var.operator_member])) : trimprefix(m, "user:")]))
  viewer_emails          = join(",", sort([for m in setunion(var.additional_viewer_members, toset([var.viewer_member])) : trimprefix(m, "user:")]))
  additional_iap_members = setsubtract(setunion(var.additional_operator_members, var.additional_viewer_members), toset([var.viewer_member, var.operator_member]))
  project_number         = data.google_project.target.number
  controller_url         = "https://spotci-controller-${local.project_number}.${var.region}.run.app"
  console_url            = "https://spotci-console-${local.project_number}.${var.region}.run.app"
  mcp_origin             = "https://spotci-mcp-${local.project_number}.${var.region}.run.app"
  additional_sizes       = setsubtract(toset(["e2-highcpu-2", "e2-standard-2", "e2-standard-4", "e2-standard-8", "e2-standard-16"]), toset([var.machine_type]))
  size_pools             = merge({ (var.machine_type) = "spotci-workers" }, { for size in local.additional_sizes : size => "spotci-workers-${size}" })
  console_audience       = "/projects/${local.project_number}/locations/${var.region}/services/spotci-console"
  accounts               = { for role in ["webhook", "controller", "worker", "tasks", "console", "mcp"] : role => "spotci-${role}@${var.project}.iam.gserviceaccount.com" }
  common_env = {
    PROJECT_ID                     = var.project
    REGION                         = var.region
    POOL_NAME                      = "spotci-workers"
    GITHUB_ORG                     = var.github_org
    GITHUB_REPOSITORY              = var.github_repository
    GITHUB_APP_ID                  = var.github_app_id
    GITHUB_INSTALLATION_ID         = var.github_installation_id
    GITHUB_RUNNER_GROUP_ID         = var.github_runner_group_id
    CONTROLLER_URL                 = local.controller_url
    TASK_QUEUE                     = var.reconcile_queue_name
    TASK_SERVICE_ACCOUNT           = local.accounts.tasks
    WORKER_SERVICE_ACCOUNT         = local.accounts.worker
    API_SERVICE_ACCOUNT            = local.accounts.console
    MCP_SERVICE_ACCOUNT            = var.enable_remote_mcp ? local.accounts.mcp : ""
    SPOTCI_DEFAULT_SIZE            = var.machine_type
    SPOTCI_SIZE_POOLS              = jsonencode(local.size_pools)
    SPOTCI_PREWARM_BUDGET_MICROS   = tostring(var.prewarm_budget_micros)
    SPOTCI_PREWARM_MINUTES         = tostring(var.prewarm_minutes)
    SPOTCI_SIZE_RATES              = jsonencode(var.size_rates)
    SPOTCI_OPERATOR_EMAIL          = local.operator_emails
    SPOTCI_MAX_CAPACITY            = tostring(var.max_capacity)
    HISTORY_BUCKET                 = "${var.project}-spotci-history"
    SPOTCI_SECONDARY_REGION        = var.secondary_region
    SPOTCI_SECONDARY_SIZE_POOLS    = jsonencode(local.secondary_size_pools)
    SPOTCI_PRIMARY_REGION_LIMIT    = tostring(local.regional_enabled ? local.primary_effective_cap : 0)
    SPOTCI_SECONDARY_REGION_LIMIT  = tostring(local.regional_enabled ? local.secondary_effective_cap : 0)
    SPOTCI_CONTAINER_CONFIG        = var.container_config
    SPOTCI_CONTAINER_HOST_IMAGE_ID = var.container_host_image_id
  }
}

resource "google_cloud_run_v2_service" "controller" {
  for_each            = toset(["webhook", "controller"])
  name                = "spotci-${each.key}"
  location            = var.region
  ingress             = "INGRESS_TRAFFIC_ALL"
  deletion_protection = false
  template {
    service_account = local.accounts[each.key]
    scaling { max_instance_count = 2 }
    containers {
      image   = var.service_image
      command = ["/controller"]
      dynamic "env" {
        for_each = merge(local.common_env, { MODE = each.key }, each.key == "webhook" ? { GITHUB_WEBHOOK_SECRET_FILE = "/secrets/webhook/value" } : { GITHUB_PRIVATE_KEY_FILE = "/secrets/app/value" })
        content {
          name  = env.key
          value = env.value
        }
      }
      volume_mounts {
        name       = "app-secret"
        mount_path = each.key == "webhook" ? "/secrets/webhook" : "/secrets/app"
      }
      startup_probe {
        http_get { path = "/health" }
        period_seconds    = 5
        failure_threshold = 12
      }
    }
    volumes {
      name = "app-secret"
      secret {
        secret = each.key == "webhook" ? "spotci-github-webhook-secret" : "spotci-github-app-key"
        items {
          version = "latest"
          path    = "value"
        }
      }
    }
  }
}
resource "google_cloud_run_v2_service_iam_member" "webhook" {
  location = var.region
  name     = google_cloud_run_v2_service.controller["webhook"].name
  role     = "roles/run.invoker"
  member   = "allUsers"
}
resource "google_cloud_run_v2_service_iam_member" "controller" {
  for_each = toset(concat(["worker", "tasks", "console"], var.enable_remote_mcp ? ["mcp"] : []))
  location = var.region
  name     = google_cloud_run_v2_service.controller["controller"].name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${local.accounts[each.key]}"
}
resource "google_cloud_run_v2_service_iam_member" "container_host" {
  count    = try(jsondecode(var.container_config).enabled, false) ? 1 : 0
  location = var.region
  name     = google_cloud_run_v2_service.controller["controller"].name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${local.container_managed ? google_service_account.container_host[0].email : try(jsondecode(var.container_config).service_account, "")}"
}
resource "google_cloud_run_v2_service" "console" {
  name                = "spotci-console"
  location            = var.region
  ingress             = "INGRESS_TRAFFIC_ALL"
  iap_enabled         = var.enable_iap
  deletion_protection = false
  template {
    service_account = local.accounts.console
    scaling { max_instance_count = 2 }
    containers {
      image   = var.service_image
      command = ["/console"]
      env {
        name  = "CONTROLLER_URL"
        value = local.controller_url
      }
      env {
        name  = "IAP_AUDIENCE"
        value = local.console_audience
      }
      env {
        name  = "PROJECT_ID"
        value = var.project
      }
      env {
        name  = "CONSOLE_URL"
        value = local.console_url
      }
      env {
        name  = "MCP_URL"
        value = var.enable_remote_mcp ? "${local.mcp_origin}/mcp" : ""
      }
      env {
        name  = "SPOTCI_OPERATOR_EMAIL"
        value = local.operator_emails
      }
      startup_probe {
        http_get { path = "/health" }
        period_seconds    = 5
        failure_threshold = 12
      }
    }
  }
}
resource "google_cloud_run_v2_service" "mcp" {
  count               = var.enable_remote_mcp ? 1 : 0
  name                = "spotci-mcp"
  location            = var.region
  ingress             = "INGRESS_TRAFFIC_ALL"
  deletion_protection = false
  template {
    service_account = local.accounts.mcp
    scaling { max_instance_count = 2 }
    containers {
      image   = var.service_image
      command = ["/mcp"]
      dynamic "env" {
        for_each = {
          PROJECT_ID               = var.project
          CONTROLLER_URL           = local.controller_url
          CONSOLE_URL              = local.console_url
          MCP_ORIGIN               = local.mcp_origin
          MCP_ALLOWED_EMAIL        = local.viewer_emails
          SPOTCI_OPERATOR_EMAIL    = local.operator_emails
          GOOGLE_OAUTH_CLIENT_FILE = "/secrets/mcp/client.json"
        }
        content {
          name  = env.key
          value = env.value
        }
      }
      volume_mounts {
        name       = "oauth-client"
        mount_path = "/secrets/mcp"
      }
      startup_probe {
        http_get { path = "/health" }
        period_seconds    = 5
        failure_threshold = 12
      }
    }
    volumes {
      name = "oauth-client"
      secret {
        secret = "spotci-mcp-google-oauth-client"
        items {
          version = "latest"
          path    = "client.json"
        }
      }
    }
  }
  lifecycle {
    precondition {
      condition     = startswith(var.viewer_member, "user:")
      error_message = "Remote MCP requires an explicitly configured Google user account."
    }
  }
}

resource "google_cloud_run_v2_service_iam_member" "mcp_public" {
  count    = var.enable_remote_mcp ? 1 : 0
  location = var.region
  name     = google_cloud_run_v2_service.mcp[0].name
  role     = "roles/run.invoker"
  member   = "allUsers"
}
resource "google_cloud_run_v2_service_iam_member" "console_iap" {
  count    = var.enable_iap ? 1 : 0
  location = var.region
  name     = google_cloud_run_v2_service.console.name
  role     = "roles/run.invoker"
  member   = "serviceAccount:service-${local.project_number}@gcp-sa-iap.iam.gserviceaccount.com"
}
resource "google_iap_web_cloud_run_service_iam_member" "console_viewer" {
  count                  = var.enable_iap ? 1 : 0
  project                = var.project
  location               = var.region
  cloud_run_service_name = google_cloud_run_v2_service.console.name
  role                   = "roles/iap.httpsResourceAccessor"
  member                 = var.viewer_member
}
resource "google_iap_web_cloud_run_service_iam_member" "console_operator" {
  count                  = var.enable_iap && var.operator_member != "" && var.operator_member != var.viewer_member ? 1 : 0
  project                = var.project
  location               = var.region
  cloud_run_service_name = google_cloud_run_v2_service.console.name
  role                   = "roles/iap.httpsResourceAccessor"
  member                 = var.operator_member
}
resource "google_iap_web_cloud_run_service_iam_member" "additional_console_users" {
  for_each               = var.enable_iap ? local.additional_iap_members : toset([])
  project                = var.project
  location               = var.region
  cloud_run_service_name = google_cloud_run_v2_service.console.name
  role                   = "roles/iap.httpsResourceAccessor"
  member                 = each.value
}
resource "google_cloud_scheduler_job" "reconcile" {
  region   = var.region
  name     = "spotci-reconcile"
  schedule = "* * * * *"
  http_target {
    uri         = "${local.controller_url}/reconcile"
    http_method = "POST"
    oidc_token {
      service_account_email = local.accounts.tasks
      audience              = local.controller_url
    }
  }
}

resource "google_compute_instance_template" "worker" {
  name_prefix  = "spotci-worker-"
  machine_type = var.machine_type
  region       = var.region
  disk {
    source_image = var.runner_image
    boot         = true
    auto_delete  = true
    disk_size_gb = 30
    disk_type    = "pd-balanced"
  }
  network_interface {
    subnetwork = "projects/${var.project}/regions/${var.region}/subnetworks/spotci-workers"
    access_config {}
  }
  metadata = {
    "spotci-controller-url"  = local.controller_url
    "block-project-ssh-keys" = "true"
  }
  scheduling {
    provisioning_model          = "SPOT"
    preemptible                 = true
    automatic_restart           = false
    on_host_maintenance         = "TERMINATE"
    instance_termination_action = "STOP" # The MIG owns instance deletion and boot-disk cleanup.
  }
  service_account {
    email  = local.accounts.worker
    scopes = ["cloud-platform"]
  }
  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }
  lifecycle { create_before_destroy = true }
  labels = { spotci = "worker" }
}
resource "google_compute_region_instance_group_manager" "worker" {
  name                      = "spotci-workers"
  base_instance_name        = "spotci-worker"
  region                    = var.region
  distribution_policy_zones = [var.zone]
  target_size               = 0
  version { instance_template = google_compute_instance_template.worker.self_link }
  update_policy {
    type                  = "OPPORTUNISTIC"
    minimal_action        = "REPLACE"
    max_surge_fixed       = 0
    max_unavailable_fixed = 1
  }
  lifecycle { ignore_changes = [target_size] }
}
resource "google_compute_instance_template" "adaptive_worker" {
  for_each     = local.additional_sizes
  name_prefix  = "spotci-worker-${each.key}-"
  machine_type = each.key
  region       = var.region
  disk {
    source_image = var.runner_image
    boot         = true
    auto_delete  = true
    disk_size_gb = 30
    disk_type    = "pd-balanced"
  }
  network_interface {
    subnetwork = "projects/${var.project}/regions/${var.region}/subnetworks/spotci-workers"
    access_config {}
  }
  metadata = {
    "spotci-controller-url"  = local.controller_url
    "block-project-ssh-keys" = "true"
  }
  scheduling {
    provisioning_model          = "SPOT"
    preemptible                 = true
    automatic_restart           = false
    on_host_maintenance         = "TERMINATE"
    instance_termination_action = "STOP"
  }
  service_account {
    email  = local.accounts.worker
    scopes = ["cloud-platform"]
  }
  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }
  lifecycle { create_before_destroy = true }
  labels = { spotci = "worker" }
}
resource "google_compute_region_instance_group_manager" "adaptive_worker" {
  for_each                  = local.additional_sizes
  name                      = local.size_pools[each.key]
  base_instance_name        = "spotci-worker-${each.key}"
  region                    = var.region
  distribution_policy_zones = [var.zone]
  target_size               = 0
  version { instance_template = google_compute_instance_template.adaptive_worker[each.key].self_link }
  update_policy {
    type                  = "OPPORTUNISTIC"
    minimal_action        = "REPLACE"
    max_surge_fixed       = 0
    max_unavailable_fixed = 1
  }
  lifecycle { ignore_changes = [target_size] }
}
output "webhook_url" { value = "${google_cloud_run_v2_service.controller["webhook"].uri}/webhooks/github" }
output "controller_url" { value = local.controller_url }
output "console_url" { value = google_cloud_run_v2_service.console.uri }
output "mcp_url" { value = var.enable_remote_mcp ? "${local.mcp_origin}/mcp" : null }

# Optional independently managed shared executor host. The default installation
# creates no container host or additional compute capacity.
variable "container_host_image" {
  type    = string
  default = ""
}
variable "container_host_image_id" {
  type    = string
  default = ""
}
locals {
  container_managed = try(jsondecode(var.container_config).enabled && jsondecode(var.container_config).managed_pool != null, false)
  container_pool    = try(jsondecode(var.container_config).managed_pool, null)
}
resource "google_service_account" "container_host" {
  count        = local.container_managed ? 1 : 0
  account_id   = "spotci-container-host"
  display_name = "SpotCI isolated container host"
}
resource "google_compute_instance_template" "container_host" {
  count        = local.container_managed ? 1 : 0
  name_prefix  = "spotci-container-host-"
  machine_type = local.container_pool.machine_type
  region       = var.region
  disk {
    source_image = var.container_host_image
    boot         = true
    auto_delete  = true
    disk_size_gb = 50
    disk_type    = "pd-balanced"
  }
  network_interface {
    subnetwork = "projects/${var.project}/regions/${var.region}/subnetworks/spotci-workers"
    access_config {}
  }
  metadata = {
    "spotci-controller-url"  = local.controller_url
    "block-project-ssh-keys" = "true"
  }
  scheduling {
    provisioning_model          = "SPOT"
    preemptible                 = true
    automatic_restart           = false
    on_host_maintenance         = "TERMINATE"
    instance_termination_action = "STOP"
  }
  service_account {
    email  = google_service_account.container_host[0].email
    scopes = ["cloud-platform"]
  }
  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }
  lifecycle {
    create_before_destroy = true
    precondition {
      condition     = var.container_host_image != "" && can(regex("^[0-9]+$", var.container_host_image_id)) && local.container_pool.region == var.region && local.container_pool.name != "spotci-workers" && jsondecode(var.container_config).service_account == google_service_account.container_host[0].email
      error_message = "A separate pinned container host image and distinct primary-region pool are required."
    }
  }
  labels = { spotci = "container-host" }
}
resource "google_compute_region_instance_group_manager" "container_host" {
  count                     = local.container_managed ? 1 : 0
  name                      = local.container_pool.name
  base_instance_name        = "spotci-container-host"
  region                    = var.region
  distribution_policy_zones = [var.zone]
  target_size               = 0
  version { instance_template = google_compute_instance_template.container_host[0].self_link }
  update_policy {
    type                  = "OPPORTUNISTIC"
    minimal_action        = "REPLACE"
    max_surge_fixed       = 0
    max_unavailable_fixed = 1
  }
  lifecycle { ignore_changes = [target_size] }
}
output "installation_settings" {
  description = "Installation options preserved across verified release changes. Keep private."
  sensitive   = true
  value = {
    project                     = var.project
    region                      = var.region
    reconcile_queue_name        = var.reconcile_queue_name
    zone                        = var.zone
    secondary_region            = var.secondary_region
    secondary_zone              = var.secondary_zone
    primary_region_limit        = var.primary_region_limit
    secondary_region_limit      = var.secondary_region_limit
    github_org                  = var.github_org
    github_repository           = var.github_repository
    github_app_id               = var.github_app_id
    github_installation_id      = var.github_installation_id
    github_runner_group_id      = var.github_runner_group_id
    viewer_member               = var.viewer_member
    operator_member             = var.operator_member
    additional_operator_members = var.additional_operator_members
    additional_viewer_members   = var.additional_viewer_members
    max_capacity                = var.max_capacity
    machine_type                = var.machine_type
    prewarm_budget_micros       = var.prewarm_budget_micros
    prewarm_minutes             = var.prewarm_minutes
    size_rates                  = var.size_rates
    enable_remote_mcp           = var.enable_remote_mcp
    container_config            = var.container_config
    container_host_image        = var.container_host_image
    container_host_image_id     = var.container_host_image_id
  }
}
