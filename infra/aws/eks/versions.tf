terraform {
  required_version = "~> 1.13.14"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "6.75.0"
    }
  }

  # The wrapper passes the state path with -backend-config=path=..., so the state is a file in the
  # private directory and never in the working tree.
  backend "local" {}
}

provider "aws" {
  region = var.region
  # A login to the wrong account fails before any change.
  allowed_account_ids = [var.aws_account_id]

  # On every resource that takes tags, so that a teardown or a scan matches this cluster and nothing else.
  default_tags {
    tags = { "drydock:cluster" = var.cluster_name }
  }
}
