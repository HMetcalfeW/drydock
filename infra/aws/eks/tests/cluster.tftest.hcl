# The control plane: who reaches it, who may act on it, what it logs and the role it runs as.
# Run with -var-file=eks.tfvars.example. The provider is mocked, so an apply creates nothing.
mock_provider "aws" {
  # The mock invents computed values, and the provider validates ARNs, so give the ARN a valid shape.
  mock_resource "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::111122223333:role/mock"
    }
  }
}

run "the_api_server_admits_only_the_list" {
  variables {
    api_allowed_cidrs = ["203.0.113.7/32", "203.0.113.0/24"]
  }

  assert {
    condition     = aws_eks_cluster.main.vpc_config[0].public_access_cidrs == toset(var.api_allowed_cidrs)
    error_message = "the public endpoint admits exactly api_allowed_cidrs"
  }

  assert {
    condition     = aws_eks_cluster.main.vpc_config[0].endpoint_private_access && aws_eks_cluster.main.vpc_config[0].endpoint_public_access
    error_message = "nodes use the private endpoint and the operator the limited public one"
  }

  assert {
    condition     = aws_eks_cluster.main.vpc_config[0].subnet_ids == toset([for s in aws_subnet.private : s.id])
    error_message = "the control plane's interfaces are in the private subnets"
  }
}

run "access_is_by_entry_only" {
  assert {
    condition     = aws_eks_cluster.main.access_config[0].authentication_mode == "API"
    error_message = "access is by access entry, never the aws-auth ConfigMap"
  }

  assert {
    condition     = aws_eks_cluster.main.access_config[0].bootstrap_cluster_creator_admin_permissions == false
    error_message = "whoever creates the cluster gets no admin rights"
  }
}

run "the_cluster" {
  assert {
    condition     = aws_eks_cluster.main.name == "eks-drydock" && aws_eks_cluster.main.version == "1.37"
    error_message = "the cluster has the default name and Kubernetes version"
  }

  assert {
    condition     = aws_eks_cluster.main.bootstrap_self_managed_addons == false
    error_message = "EKS installs none of the unmanaged add-ons"
  }

  assert {
    condition     = aws_eks_cluster.main.upgrade_policy[0].support_type == "STANDARD"
    error_message = "the cluster never runs into paid extended support"
  }

  assert {
    condition     = aws_eks_cluster.main.deletion_protection == false
    error_message = "a teardown can delete the cluster"
  }

  assert {
    condition     = aws_eks_cluster.main.role_arn == aws_iam_role.cluster.arn
    error_message = "the cluster runs as the cluster role"
  }
}

run "the_log_group" {
  assert {
    condition     = aws_cloudwatch_log_group.cluster.name == "/aws/eks/eks-drydock/cluster" && aws_cloudwatch_log_group.cluster.retention_in_days == 7
    error_message = "the control plane logs to the group EKS names, kept for 7 days"
  }

  assert {
    condition     = aws_eks_cluster.main.enabled_cluster_log_types == toset(["audit", "authenticator"])
    error_message = "the audit and authenticator logs are on"
  }
}

run "the_cluster_role" {
  assert {
    condition     = aws_iam_role.cluster.name == "eks-drydock-cluster"
    error_message = "the role is named for the cluster"
  }

  assert {
    condition     = aws_iam_role.cluster.permissions_boundary == "arn:aws:iam::${var.aws_account_id}:policy/DrydockEksBoundary"
    error_message = "the role carries the boundary"
  }

  assert {
    condition = jsondecode(aws_iam_role.cluster.assume_role_policy) == jsondecode(jsonencode({
      Version = "2012-10-17"
      Statement = [{
        Effect    = "Allow"
        Principal = { Service = "eks.amazonaws.com" }
        Action    = "sts:AssumeRole"
      }]
    }))
    error_message = "only the EKS service assumes the role"
  }

  assert {
    condition     = aws_iam_role_policy_attachment.cluster.role == aws_iam_role.cluster.name && aws_iam_role_policy_attachment.cluster.policy_arn == "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"
    error_message = "the role has the EKS cluster policy"
  }
}

run "another_name_version_and_retention" {
  variables {
    cluster_name         = "drydock-test"
    kubernetes_version   = "1.36"
    log_retention_days   = 30
    cluster_log_types    = []
    boundary_policy_name = "OtherBoundary"
  }

  assert {
    condition     = aws_eks_cluster.main.name == "drydock-test" && aws_eks_cluster.main.version == "1.36" && aws_iam_role.cluster.name == "drydock-test-cluster"
    error_message = "names and version follow the inputs"
  }

  assert {
    condition     = aws_cloudwatch_log_group.cluster.name == "/aws/eks/drydock-test/cluster" && aws_cloudwatch_log_group.cluster.retention_in_days == 30
    error_message = "the log group follows the cluster name and the retention"
  }

  assert {
    condition     = length(aws_eks_cluster.main.enabled_cluster_log_types) == 0 && aws_iam_role.cluster.permissions_boundary == "arn:aws:iam::${var.aws_account_id}:policy/OtherBoundary"
    error_message = "the log types and the boundary follow the inputs"
  }
}
