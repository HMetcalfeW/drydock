terraform {
  required_version = "~> 1.13.14"

  required_providers {
    kind = {
      source  = "tehcyx/kind"
      version = "0.13.0"
    }
  }
}
