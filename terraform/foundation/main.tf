terraform {
  required_version = ">= 1.8"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.50.0"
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


provider "google" {
  project = var.project
  region  = var.region
}

data "google_project" "target" { project_id = var.project }

resource "google_service_account" "runtime" {
  for_each     = toset(["webhook", "controller", "worker", "tasks", "console", "mcp", "build", "image-builder"])
  account_id   = "spotci-${each.key}"
  display_name = "SpotCI ${each.key}"
}

locals {
  project_roles = {
    webhook-datastore    = ["webhook", "roles/datastore.user"]
    controller-datastore = ["controller", "roles/datastore.user"]
    build-logs           = ["build", "roles/logging.logWriter"]
    image-builder-logs   = ["image-builder", "roles/logging.logWriter"]
  }
}

resource "google_project_iam_member" "runtime" {
  for_each = local.project_roles
  project  = var.project
  role     = each.value[1]
  member   = "serviceAccount:${google_service_account.runtime[each.value[0]].email}"
}

resource "google_project_iam_custom_role" "pool" {
  role_id = "spotciPoolController"
  title   = "SpotCI pool controller"
  permissions = [
    "compute.instanceGroupManagers.get", "compute.instanceGroupManagers.list", "compute.instanceGroupManagers.update",
    "compute.instances.get", "compute.instances.list", "compute.instances.delete",
    "compute.regionOperations.get", "compute.zoneOperations.get", "compute.disks.get", "compute.disks.list"
  ]
}
resource "google_project_iam_member" "pool" {
  project = var.project
  role    = google_project_iam_custom_role.pool.name
  member  = "serviceAccount:${google_service_account.runtime["controller"].email}"
}

resource "google_compute_network" "worker" {
  name                    = "spotci"
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "worker" {
  name          = "spotci-workers"
  region        = var.region
  network       = google_compute_network.worker.id
  ip_cidr_range = "10.84.0.0/24"
}

resource "google_artifact_registry_repository" "release" {
  location      = var.region
  repository_id = "spotci"
  format        = "DOCKER"
  description   = "SpotCI service artifacts"
}
resource "google_artifact_registry_repository_iam_member" "build" {
  location   = var.region
  repository = google_artifact_registry_repository.release.name
  role       = "roles/artifactregistry.writer"
  member     = "serviceAccount:${google_service_account.runtime["build"].email}"
}

resource "google_firestore_database" "state" {
  project                 = var.project
  name                    = "(default)"
  location_id             = var.region
  type                    = "DATASTORE_MODE"
  delete_protection_state = "DELETE_PROTECTION_ENABLED"
}
resource "google_firestore_index" "ordered_history" {
  for_each    = toset(["SpotCIJobIndex", "SpotCIWorker", "SpotCIAudit", "SpotCIAuditByOperation"])
  project     = var.project
  database    = google_firestore_database.state.name
  collection  = each.key
  query_scope = "COLLECTION_RECURSIVE"
  api_scope   = "DATASTORE_MODE_API"
  fields {
    field_path = "__name__"
    order      = "DESCENDING"
  }
}
resource "google_firestore_database" "mcp_auth" {
  project                 = var.project
  name                    = "spotci-mcp-auth"
  location_id             = var.region
  type                    = "DATASTORE_MODE"
  delete_protection_state = "DELETE_PROTECTION_ENABLED"
}

resource "google_project_iam_member" "mcp_auth" {
  project = var.project
  role    = "roles/datastore.user"
  member  = "serviceAccount:${google_service_account.runtime["mcp"].email}"
  condition {
    title      = "SpotCIMCPAuthorizationOnly"
    expression = "resource.name == 'projects/${var.project}/databases/${google_firestore_database.mcp_auth.name}'"
  }
}
resource "google_storage_bucket" "history" {
  name                        = "${var.project}-spotci-history"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  lifecycle_rule {
    condition { age = 90 }
    action { type = "Delete" }
  }
}
resource "google_storage_bucket" "build" {
  name                        = "${var.project}-spotci-build"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  lifecycle_rule {
    condition { age = 7 }
    action { type = "Delete" }
  }
}
resource "google_storage_bucket_iam_member" "build" {
  bucket = google_storage_bucket.build.name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.runtime["build"].email}"
}
resource "google_storage_bucket_iam_member" "image_builder" {
  bucket = google_storage_bucket.build.name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.runtime["image-builder"].email}"
}
resource "google_storage_bucket_iam_member" "controller_history" {
  bucket = google_storage_bucket.history.name
  role   = "roles/storage.objectUser"
  member = "serviceAccount:${google_service_account.runtime["controller"].email}"
}

resource "google_secret_manager_secret" "app" {
  for_each  = toset(["github-app-key", "github-webhook-secret", "mcp-google-oauth-client"])
  secret_id = "spotci-${each.key}"
  replication {
    auto {}
  }
}
resource "google_secret_manager_secret_iam_member" "app" {
  for_each = {
    github-app-key          = "controller"
    github-webhook-secret   = "webhook"
    mcp-google-oauth-client = "mcp"
  }
  secret_id = google_secret_manager_secret.app[each.key].id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.runtime[each.value].email}"
}
resource "google_cloud_tasks_queue" "reconcile" {
  name     = var.reconcile_queue_name
  location = var.region
  rate_limits {
    max_concurrent_dispatches = 1
    max_dispatches_per_second = 2
  }
  retry_config {
    max_attempts = 20
    min_backoff  = "2s"
    max_backoff  = "60s"
  }
}
resource "google_cloud_tasks_queue_iam_member" "enqueue" {
  for_each = toset(["webhook", "controller"])
  location = var.region
  name     = google_cloud_tasks_queue.reconcile.name
  role     = "roles/cloudtasks.enqueuer"
  member   = "serviceAccount:${google_service_account.runtime[each.key].email}"
}
resource "google_service_account_iam_member" "task_identity" {
  for_each           = toset(["webhook", "controller"])
  service_account_id = google_service_account.runtime["tasks"].name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.runtime[each.key].email}"
}

output "registry" { value = "${var.region}-docker.pkg.dev/${var.project}/${google_artifact_registry_repository.release.repository_id}" }
output "build_bucket" { value = google_storage_bucket.build.name }
output "history_bucket" { value = google_storage_bucket.history.name }
output "service_accounts" { value = { for key, value in google_service_account.runtime : key => value.email } }

resource "google_storage_bucket_iam_member" "image_builder_completion" {
  bucket = google_storage_bucket.build.name
  role   = "roles/storage.objectCreator"
  member = "serviceAccount:${google_service_account.runtime["image-builder"].email}"
}

output "reconcile_queue_name" { value = google_cloud_tasks_queue.reconcile.name }
