# The add-ons, each at the version EKS picks for the cluster's Kubernetes version when it makes the add-on. A
# new Kubernetes version does not move them (docs/eks.md, "Upgrade Kubernetes, the nodes and the add-ons").
# The cluster is made with bootstrap_self_managed_addons off, so nothing else installs any of them.

locals {
  # EKS's default Corefile and one line more: the rewrite after ready, which is SNAPSHOT_DNS_LINE of
  # hack/lib.sh. Without it a sandbox cannot resolve the snapshot store's name. The add-on writes over
  # a hand edit of the ConfigMap, so the line belongs here.
  coredns_corefile = <<-EOT
    .:53 {
        errors
        health {
            lameduck 5s
        }
        ready
        rewrite name exact drydock-snapshots.kagent.svc drydock-snapshots.kagent.svc.cluster.local
        kubernetes cluster.local in-addr.arpa ip6.arpa {
            pods insecure
            fallthrough in-addr.arpa ip6.arpa
        }
        prometheus :9153
        forward . /etc/resolv.conf
        cache 30
        loop
        reload
        loadbalance
    }
  EOT
}

resource "aws_eks_addon" "vpc_cni" {
  cluster_name                = aws_eks_cluster.main.name
  addon_name                  = "vpc-cni"
  resolve_conflicts_on_create = "OVERWRITE"
  resolve_conflicts_on_update = "OVERWRITE"

  # Prefix delegation gives each node enough pod addresses. The values are strings.
  configuration_values = jsonencode({
    env                 = { ENABLE_PREFIX_DELEGATION = "true" }
    enableNetworkPolicy = "true"
  })
}

resource "aws_eks_addon" "kube_proxy" {
  cluster_name                = aws_eks_cluster.main.name
  addon_name                  = "kube-proxy"
  resolve_conflicts_on_create = "OVERWRITE"
  resolve_conflicts_on_update = "OVERWRITE"
}

resource "aws_eks_addon" "pod_identity_agent" {
  cluster_name                = aws_eks_cluster.main.name
  addon_name                  = "eks-pod-identity-agent"
  resolve_conflicts_on_create = "OVERWRITE"
  resolve_conflicts_on_update = "OVERWRITE"
}

resource "aws_eks_addon" "coredns" {
  cluster_name                = aws_eks_cluster.main.name
  addon_name                  = "coredns"
  resolve_conflicts_on_create = "OVERWRITE"
  resolve_conflicts_on_update = "OVERWRITE"
  configuration_values        = jsonencode({ corefile = local.coredns_corefile })

  depends_on = [aws_eks_node_group.system]
}

resource "aws_eks_addon" "ebs_csi" {
  cluster_name                = aws_eks_cluster.main.name
  addon_name                  = "aws-ebs-csi-driver"
  resolve_conflicts_on_create = "OVERWRITE"
  resolve_conflicts_on_update = "OVERWRITE"

  # Every volume the driver makes carries the cluster's tag, so that a scan after a teardown finds it.
  configuration_values = jsonencode({
    controller = { extraVolumeTags = { "drydock:cluster" = var.cluster_name } }
  })

  pod_identity_association {
    role_arn        = aws_iam_role.ebs_csi.arn
    service_account = "ebs-csi-controller-sa"
  }

  depends_on = [
    aws_eks_node_group.system,
    aws_eks_addon.pod_identity_agent,
    aws_iam_role_policy_attachment.ebs_csi,
    aws_iam_role_policy.ebs_csi,
  ]
}
