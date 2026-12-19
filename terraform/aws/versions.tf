terraform {
  required_version = ">= 1.8"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
}

provider "aws" {
  region              = var.region
  allowed_account_ids = [var.account_id]
  default_tags {
    tags = {
      Application  = "SpotCI"
      Installation = var.pool
    }
  }
}

data "aws_caller_identity" "current" {}
data "aws_partition" "current" {}
