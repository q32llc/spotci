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
variable "repository" { type = string }
variable "repository_id" { type = string }
provider "google" { project = var.project }
resource "google_service_account" "deployer" {
  account_id   = "spotci-recovery"
  display_name = "SpotCI independent hosted recovery"
}
resource "google_iam_workload_identity_pool" "github" {
  workload_identity_pool_id = "spotci-github"
  display_name              = "SpotCI recovery"
}
resource "google_iam_workload_identity_pool_provider" "github" {
  workload_identity_pool_id          = google_iam_workload_identity_pool.github.workload_identity_pool_id
  workload_identity_pool_provider_id = "github-actions"
  attribute_mapping = {
    "google.subject"          = "assertion.sub"
    "attribute.repository_id" = "assertion.repository_id"
  }
  # GitHub's immutable subject format includes owner and repository IDs.
  # Bind the same trust boundary directly to the signed claims in either format.
  attribute_condition = "assertion.repository_id == '${var.repository_id}' && assertion.repository == '${var.repository}' && assertion.ref == 'refs/heads/main' && assertion.environment == 'spotci-recovery'"
  oidc { issuer_uri = "https://token.actions.githubusercontent.com" }
}
resource "google_service_account_iam_member" "github" {
  service_account_id = google_service_account.deployer.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository_id/${var.repository_id}"
}
resource "google_project_iam_member" "deployer" {
  for_each = toset([
    "roles/viewer", "roles/iam.securityReviewer", "roles/serviceusage.serviceUsageAdmin",
    "roles/storage.admin", "roles/compute.admin", "roles/artifactregistry.writer",
    "roles/cloudbuild.builds.editor", "roles/logging.viewer", "roles/run.admin",
    "roles/iap.admin", "roles/cloudscheduler.admin", "roles/secretmanager.viewer"
  ])
  project = var.project
  role    = each.value
  member  = "serviceAccount:${google_service_account.deployer.email}"
}
resource "google_service_account_iam_member" "runtime" {
  for_each           = toset(["webhook", "controller", "worker", "tasks", "console", "mcp", "build", "image-builder"])
  service_account_id = "projects/${var.project}/serviceAccounts/spotci-${each.key}@${var.project}.iam.gserviceaccount.com"
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.deployer.email}"
}
output "service_account" { value = google_service_account.deployer.email }
output "provider" { value = google_iam_workload_identity_pool_provider.github.name }
