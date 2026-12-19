# The tehcyx/kind provider cannot modify a cluster in place: any change to
# this resource replaces the cluster.
resource "kind_cluster" "this" {
  name            = var.cluster_name
  node_image      = var.node_image
  kubeconfig_path = var.kubeconfig_path
  wait_for_ready  = true

  kind_config {
    kind        = "Cluster"
    api_version = "kind.x-k8s.io/v1alpha4"

    node {
      role = "control-plane"

      # Parallel image pulls: the install pulls about 570 MB onto one node and
      # serialized pulls can miss readiness deadlines.
      kubeadm_config_patches = [
        <<-EOT
        kind: KubeletConfiguration
        apiVersion: kubelet.config.k8s.io/v1beta1
        serializeImagePulls: false
        maxParallelImagePulls: 4
        EOT
      ]
    }
  }
}
