# The roles: boundary, trust and policies, and the two trust outputs.
# Run with -var-file=eks.tfvars.example. The provider is mocked, so an apply creates nothing.
mock_provider "aws" {
  # The mock invents computed values, and the provider validates ARNs, so give the ARN a valid shape.
  mock_resource "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::111122223333:role/mock"
    }
  }
}

run "the_roles" {
  variables {
    boundary_policy_name        = "OtherBoundary"
    operator_trusted_principals = ["arn:aws:iam::111122223333:role/drydock-operator-signin"]
    caller_trusted_principals   = ["arn:aws:iam::111122223333:role/drydock-caller-signin"]
    operator_aws_profile        = "operator-profile"
    caller_aws_profile          = "caller-profile"
  }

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

  # A certificate authority as EKS gives it: the base64 of a PEM block.
  override_resource {
    target = aws_eks_cluster.main
    values = {
      endpoint              = "https://0123456789ABCDEF0123456789ABCDEF.gr7.us-east-1.eks.amazonaws.com"
      certificate_authority = [{ data = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCmMzbHVkR2hsZEdsagotLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tCg==" }]
    }
  }

  assert {
    condition     = alltrue([for r in [aws_iam_role.cluster, aws_iam_role.node, aws_iam_role.ebs_csi, aws_iam_role.operator, aws_iam_role.caller] : r.permissions_boundary == "arn:aws:iam::${var.aws_account_id}:policy/OtherBoundary"])
    error_message = "every role carries the boundary"
  }

  assert {
    condition     = join(",", [aws_iam_role.ebs_csi.name, aws_iam_role.operator.name, aws_iam_role.caller.name]) == "eks-drydock-ebs-csi,eks-drydock-operator,eks-drydock-caller"
    error_message = "the roles are named for the cluster"
  }

  assert {
    condition = jsondecode(aws_iam_role.operator.assume_role_policy) == jsondecode(jsonencode({
      Version = "2012-10-17"
      Statement = [{
        Sid       = "AssumeFromTheNamedPrincipals"
        Effect    = "Allow"
        Principal = { AWS = "arn:aws:iam::${var.aws_account_id}:root" }
        Action    = "sts:AssumeRole"
        Condition = { ArnLike = { "aws:PrincipalArn" = var.operator_trusted_principals } }
      }]
    }))
    error_message = "the operator role trusts this account, narrowed to exactly the operator's principals"
  }

  assert {
    condition = jsondecode(aws_iam_role.caller.assume_role_policy) == jsondecode(jsonencode({
      Version = "2012-10-17"
      Statement = [{
        Sid       = "AssumeFromTheNamedPrincipals"
        Effect    = "Allow"
        Principal = { AWS = "arn:aws:iam::${var.aws_account_id}:root" }
        Action    = "sts:AssumeRole"
        Condition = { ArnLike = { "aws:PrincipalArn" = var.caller_trusted_principals } }
      }]
    }))
    error_message = "the caller role trusts this account, narrowed to exactly the caller's principals"
  }

  assert {
    condition     = aws_iam_role.operator.max_session_duration == 3600 && aws_iam_role.caller.max_session_duration == 3600
    error_message = "a session of either role lasts an hour at most"
  }

  assert {
    condition = jsondecode(aws_iam_role.ebs_csi.assume_role_policy) == jsondecode(jsonencode({
      Version = "2012-10-17"
      Statement = [{
        Effect    = "Allow"
        Principal = { Service = "pods.eks.amazonaws.com" }
        Action    = ["sts:AssumeRole", "sts:TagSession"]
        Condition = {
          StringEquals = {
            "aws:SourceAccount"                         = var.aws_account_id
            "aws:RequestTag/kubernetes-namespace"       = "kube-system"
            "aws:RequestTag/kubernetes-service-account" = "ebs-csi-controller-sa"
          }
          ArnEquals = { "aws:SourceArn" = "arn:aws:eks:us-east-1:111122223333:cluster/eks-drydock" }
        }
      }]
    }))
    error_message = "EKS Pod Identity assumes the EBS driver's role only for this cluster's driver"
  }

  assert {
    condition     = aws_iam_role_policy_attachment.ebs_csi.role == aws_iam_role.ebs_csi.name && aws_iam_role_policy_attachment.ebs_csi.policy_arn == "arn:aws:iam::aws:policy/AmazonEBSCSIDriverPolicyV2"
    error_message = "the EBS driver has the V2 policy, which is limited to its own volumes"
  }

  assert {
    condition = aws_iam_role_policy.ebs_csi.role == aws_iam_role.ebs_csi.name && jsondecode(aws_iam_role_policy.ebs_csi.policy) == jsondecode(jsonencode({
      Version = "2012-10-17"
      Statement = [{
        Sid       = "DenyUnencryptedVolumes"
        Effect    = "Deny"
        Action    = "ec2:CreateVolume"
        Resource  = "*"
        Condition = { Bool = { "ec2:Encrypted" = "false" } }
      }]
    }))
    error_message = "encrypted disks: the EBS driver is denied an unencrypted volume"
  }

  assert {
    condition = jsondecode(output.trust) == jsondecode(jsonencode({
      api_server    = "https://0123456789ABCDEF0123456789ABCDEF.gr7.us-east-1.eks.amazonaws.com"
      api_ca_sha256 = sha256("-----BEGIN CERTIFICATE-----\nc3ludGhldGlj\n-----END CERTIFICATE-----\n")
      eks = {
        cluster_name               = "eks-drydock"
        region                     = "us-east-1"
        role_arn                   = "arn:aws:iam::111122223333:role/mock-operator"
        aws_profile                = "operator-profile"
        certificate_authority_data = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCmMzbHVkR2hsZEdsagotLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tCg=="
      }
    }))
    error_message = "trust holds the operator's role and profile and the digest of the decoded certificate authority"
  }

  assert {
    condition = jsondecode(output.caller_trust) == jsondecode(jsonencode({
      api_server    = "https://0123456789ABCDEF0123456789ABCDEF.gr7.us-east-1.eks.amazonaws.com"
      api_ca_sha256 = sha256("-----BEGIN CERTIFICATE-----\nc3ludGhldGlj\n-----END CERTIFICATE-----\n")
      eks = {
        cluster_name               = "eks-drydock"
        region                     = "us-east-1"
        role_arn                   = "arn:aws:iam::111122223333:role/mock-caller"
        aws_profile                = "caller-profile"
        certificate_authority_data = "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCmMzbHVkR2hsZEdsagotLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tCg=="
      }
    }))
    error_message = "caller_trust holds the caller's role and profile"
  }
}

run "patterns_and_profiles_are_accepted" {
  command = plan

  variables {
    operator_trusted_principals = ["arn:aws:iam::111122223333:role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_DrydockOperator_*"]
    caller_trusted_principals   = ["arn:aws:iam::111122223333:role/drydock-*", "arn:aws:iam::111122223333:role/ci"]
    operator_aws_profile        = "_sso.dev-1"
    caller_aws_profile          = "A"
  }

  assert {
    condition     = toset(jsondecode(aws_iam_role.operator.assume_role_policy).Statement[0].Condition.ArnLike["aws:PrincipalArn"]) == toset(var.operator_trusted_principals)
    error_message = "a role ARN pattern reaches the trust policy unchanged"
  }
}

# Another region and name, so that the cluster's ARN cannot be a constant.
run "the_ebs_driver_trust_names_the_cluster_of_the_inputs" {
  command = plan

  variables {
    region             = "xx-test-1"
    availability_zones = ["xx-test-1a", "xx-test-1b"]
    cluster_name       = "another-cluster"
  }

  assert {
    condition     = jsondecode(aws_iam_role.ebs_csi.assume_role_policy).Statement[0].Condition.ArnEquals["aws:SourceArn"] == "arn:aws:eks:xx-test-1:111122223333:cluster/another-cluster"
    error_message = "the EBS driver's role names the cluster by the region, account and name given"
  }
}

# One bad value of each input: every rule listed must refuse it.
run "bad_principals_and_profiles_are_refused" {
  command = plan

  variables {
    operator_trusted_principals = ["arn:aws:iam::111122223333:user/drydock-operator"]
    caller_trusted_principals   = []
    operator_aws_profile        = "-drydock"
    caller_aws_profile          = "two words"
  }

  expect_failures = [var.operator_trusted_principals, var.caller_trusted_principals, var.operator_aws_profile, var.caller_aws_profile]
}

run "more_bad_principals_and_profiles_are_refused" {
  command = plan

  variables {
    operator_trusted_principals = []
    caller_trusted_principals   = ["arn:aws:iam::111122223333:role/a*"]
    operator_aws_profile        = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    caller_aws_profile          = ".drydock"
  }

  expect_failures = [var.operator_trusted_principals, var.caller_trusted_principals, var.operator_aws_profile, var.caller_aws_profile]
}

run "another_account_and_a_wildcard_path_are_refused" {
  command = plan

  variables {
    operator_trusted_principals = ["arn:aws:iam::000000000000:role/drydock-provisioner"]
    caller_trusted_principals   = ["arn:aws:iam::111122223333:role/*/drydock-provisioner"]
  }

  expect_failures = [var.operator_trusted_principals, var.caller_trusted_principals]
}
