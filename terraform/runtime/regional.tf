variable "secondary_region" {
  type    = string
  default = ""
}
variable "secondary_zone" {
  type    = string
  default = ""
}
variable "primary_region_limit" {
  type    = number
  default = 0
}
variable "secondary_region_limit" {
  type    = number
  default = 0
}

locals {
  regional_enabled        = var.secondary_region != ""
  secondary_size_pools    = local.regional_enabled ? { for size, _ in local.size_pools : size => "spotci-workers-secondary-${size}" } : {}
  primary_effective_cap   = var.primary_region_limit == 0 ? var.max_capacity : var.primary_region_limit
  secondary_effective_cap = var.secondary_region_limit == 0 ? var.max_capacity : var.secondary_region_limit
}

resource "google_compute_subnetwork" "secondary_workers" {
  count         = local.regional_enabled ? 1 : 0
  name          = "spotci-workers-secondary"
  region        = var.secondary_region
  network       = "projects/${var.project}/global/networks/spotci"
  ip_cidr_range = "10.84.1.0/24"
  lifecycle {
    precondition {
      condition     = var.secondary_region != var.region && startswith(var.secondary_zone, "${var.secondary_region}-") && local.primary_effective_cap >= 1 && local.primary_effective_cap <= var.max_capacity && floor(local.primary_effective_cap) == local.primary_effective_cap && local.secondary_effective_cap >= 1 && local.secondary_effective_cap <= var.max_capacity && floor(local.secondary_effective_cap) == local.secondary_effective_cap
      error_message = "Set a different secondary region, its zone and integer regional limits within the installation hard cap."
    }
  }
}

resource "google_compute_instance_template" "secondary_worker" {
  for_each     = local.secondary_size_pools
  name_prefix  = "spotci-worker-secondary-${each.key}-"
  machine_type = each.key
  region       = var.secondary_region
  disk {
    source_image = var.runner_image
    boot         = true
    auto_delete  = true
    disk_size_gb = 30
    disk_type    = "pd-balanced"
  }
  network_interface {
    subnetwork = google_compute_subnetwork.secondary_workers[0].self_link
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

resource "google_compute_region_instance_group_manager" "secondary_worker" {
  for_each                  = local.secondary_size_pools
  name                      = each.value
  base_instance_name        = "spotci-worker-secondary-${each.key}"
  region                    = var.secondary_region
  distribution_policy_zones = [var.secondary_zone]
  target_size               = 0
  version { instance_template = google_compute_instance_template.secondary_worker[each.key].self_link }
  update_policy {
    type                  = "OPPORTUNISTIC"
    minimal_action        = "REPLACE"
    max_surge_fixed       = 0
    max_unavailable_fixed = 1
  }
  lifecycle { ignore_changes = [target_size] }
}
