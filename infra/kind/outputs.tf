output "kubeconfig_path" {
  description = "Path of the kubeconfig written for this cluster."
  value       = kind_cluster.this.kubeconfig_path
}

output "context_name" {
  description = "kubectl context name of the cluster."
  value       = "kind-${kind_cluster.this.name}"
}

output "endpoint" {
  description = "Kubernetes API server endpoint."
  value       = kind_cluster.this.endpoint
}
