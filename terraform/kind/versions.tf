terraform {
  required_version = "~> 1.17.3"

  required_providers {
    kind = {
      source  = "tehcyx/kind"
      version = "0.13.0"
    }
  }
}
