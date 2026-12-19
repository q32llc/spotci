variable "pool" {
  type        = string
  description = "Physical worker ASG name."
}

variable "worker_ami" {
  type        = string
  description = "Pinned worker AMI."
}

variable "instance_types" {
  type        = list(string)
  description = "Eligible worker instance types."
}

variable "max_capacity" {
  type        = number
  description = "Hard pool ceiling."
}

variable "root_volume_gib" {
  type        = number
  description = "Encrypted worker root volume size."
}

variable "subnet_ids" {
  type        = list(string)
  description = "Public subnets across eligible AZs."
}

variable "security_group_id" {
  type        = string
  description = "Outbound-only worker security group."
}

variable "worker_instance_profile" {
  type        = string
  description = "Worker IAM instance profile name."
}

variable "controller_url" {
  type        = string
  description = "API Gateway controller origin."
}

variable "region" {
  type        = string
  description = "Controller AWS region for worker signing."
}
