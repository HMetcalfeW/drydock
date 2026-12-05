variable "cluster_name" {
  type        = string
  description = "Name of the kind cluster; the kubectl context is kind-<name>."
  default     = "drydock"

  validation {
    condition     = length(var.cluster_name) > 0
    error_message = "cluster_name must not be empty."
  }
}

variable "node_image" {
  type        = string
  description = "kind node image, pinned by digest (KIND_NODE_IMAGE in install/versions.env)."

  validation {
    condition     = length(var.node_image) > 0
    error_message = "node_image must not be empty."
  }
}

variable "kubeconfig_path" {
  type        = string
  description = "Absolute path where the cluster kubeconfig is written (repo-local .kube/config)."

  validation {
    condition     = length(var.kubeconfig_path) > 0
    error_message = "kubeconfig_path must not be empty."
  }
}
