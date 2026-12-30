# The add-ons and their settings. Run with -var-file=eks.tfvars.example. The provider is mocked, so an
# apply creates nothing.
mock_provider "aws" {
  # The mock invents computed values, and the provider validates ARNs, so give the ARN a valid shape.
  mock_resource "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::111122223333:role/mock"
    }
  }
}

# A name other than the default, so that what follows the cluster's name is seen to follow it.
run "the_addons" {
  variables {
    cluster_name = "drydock-test"
  }

  override_resource {
    target = aws_iam_role.ebs_csi
    values = {
      arn = "arn:aws:iam::111122223333:role/mock-ebs-csi"
    }
  }

  assert {
    condition     = join(",", [aws_eks_addon.vpc_cni.addon_name, aws_eks_addon.kube_proxy.addon_name, aws_eks_addon.pod_identity_agent.addon_name, aws_eks_addon.coredns.addon_name, aws_eks_addon.ebs_csi.addon_name]) == "vpc-cni,kube-proxy,eks-pod-identity-agent,coredns,aws-ebs-csi-driver"
    error_message = "the five add-ons are these"
  }

  assert {
    condition     = alltrue([for a in [aws_eks_addon.vpc_cni, aws_eks_addon.kube_proxy, aws_eks_addon.pod_identity_agent, aws_eks_addon.coredns, aws_eks_addon.ebs_csi] : a.cluster_name == aws_eks_cluster.main.name && a.resolve_conflicts_on_create == "OVERWRITE" && a.resolve_conflicts_on_update == "OVERWRITE"])
    error_message = "each add-on is the cluster's and wins over what it finds"
  }

  assert {
    condition     = try(jsondecode(aws_eks_addon.vpc_cni.configuration_values).enableNetworkPolicy, "") == "true"
    error_message = "policy on: the CNI enforces NetworkPolicies"
  }

  assert {
    condition     = jsondecode(aws_eks_addon.vpc_cni.configuration_values).env.ENABLE_PREFIX_DELEGATION == "true"
    error_message = "the CNI delegates prefixes"
  }

  assert {
    condition     = contains([for l in split("\n", jsondecode(aws_eks_addon.coredns.configuration_values).corefile) : trimspace(l)], "rewrite name exact drydock-snapshots.kagent.svc drydock-snapshots.kagent.svc.cluster.local")
    error_message = "CoreDNS answers the snapshot store's short name"
  }

  assert {
    condition     = startswith(jsondecode(aws_eks_addon.coredns.configuration_values).corefile, ".:53 {\n    errors\n") && endswith(jsondecode(aws_eks_addon.coredns.configuration_values).corefile, "    loadbalance\n}\n")
    error_message = "the Corefile is one .:53 block"
  }

  assert {
    condition     = jsonencode([for p in aws_eks_addon.ebs_csi.pod_identity_association : [p.service_account, p.role_arn]]) == jsonencode([["ebs-csi-controller-sa", aws_iam_role.ebs_csi.arn]])
    error_message = "the EBS driver's controller, and only it, gets the EBS role through Pod Identity"
  }

  assert {
    condition     = jsondecode(aws_eks_addon.ebs_csi.configuration_values).controller.extraVolumeTags == { "drydock:cluster" = var.cluster_name }
    error_message = "every volume the EBS driver makes carries the cluster's tag"
  }
}
