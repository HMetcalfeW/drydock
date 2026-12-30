# Who gets into the cluster: the operator as its admin, the caller with no rights.
# Run with -var-file=eks.tfvars.example. The provider is mocked, so an apply creates nothing.
mock_provider "aws" {
  # The mock invents computed values, and the provider validates ARNs, so give the ARN a valid shape.
  mock_resource "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::111122223333:role/mock"
    }
  }
}

run "the_access_entries" {
  override_resource {
    target = aws_iam_role.operator
    values = {
      arn = "arn:aws:iam::111122223333:role/mock-operator"
    }
  }

  override_resource {
    target = aws_iam_role.caller
    values = {
      arn = "arn:aws:iam::111122223333:role/mock-caller"
    }
  }

  assert {
    condition     = aws_eks_access_entry.operator.cluster_name == aws_eks_cluster.main.name && aws_eks_access_entry.operator.principal_arn == aws_iam_role.operator.arn
    error_message = "the operator role has an entry in the cluster"
  }

  assert {
    condition     = aws_eks_access_policy_association.operator.principal_arn == aws_iam_role.operator.arn && aws_eks_access_policy_association.operator.cluster_name == aws_eks_cluster.main.name
    error_message = "the access policy goes to the operator role"
  }

  assert {
    condition     = aws_eks_access_policy_association.operator.policy_arn == "arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy" && aws_eks_access_policy_association.operator.access_scope[0].type == "cluster"
    error_message = "the operator is the cluster's admin"
  }

  assert {
    condition     = aws_eks_access_entry.caller.cluster_name == aws_eks_cluster.main.name && aws_eks_access_entry.caller.principal_arn == aws_iam_role.caller.arn
    error_message = "the caller role has an entry in the cluster"
  }

  assert {
    condition     = aws_eks_access_entry.caller.kubernetes_groups == toset(["drydock-callers"])
    error_message = "the caller is in the callers' group and no other"
  }
}
