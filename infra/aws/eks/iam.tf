# The roles of the EBS driver and of the two people who use the cluster. Their rights in the cluster are
# in access.tf.

locals {
  # Every role the module creates carries it.
  boundary_arn = "arn:aws:iam::${var.aws_account_id}:policy/${var.boundary_policy_name}"
}

# EKS Pod Identity may assume this role only for the service account kube-system/ebs-csi-controller-sa,
# which the driver's controller runs as, of this cluster in this account. An association made in another
# cluster, or for another service account, is refused.
resource "aws_iam_role" "ebs_csi" {
  name                 = "${var.cluster_name}-ebs-csi"
  permissions_boundary = local.boundary_arn

  assume_role_policy = jsonencode({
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
        ArnEquals = { "aws:SourceArn" = "arn:aws:eks:${var.region}:${var.aws_account_id}:cluster/${var.cluster_name}" }
      }
    }]
  })
}

# V2 limits the driver to volumes tagged as its own. The older policy under service-role/ lets it
# attach, detach and modify any volume of the account.
resource "aws_iam_role_policy_attachment" "ebs_csi" {
  role       = aws_iam_role.ebs_csi.name
  policy_arn = "arn:aws:iam::aws:policy/AmazonEBSCSIDriverPolicyV2"
}

# A volume claim that does not ask for encryption fails instead of making an unencrypted disk.
resource "aws_iam_role_policy" "ebs_csi" {
  name = "${var.cluster_name}-ebs-csi-encrypted-volumes"
  role = aws_iam_role.ebs_csi.name

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "DenyUnencryptedVolumes"
      Effect    = "Deny"
      Action    = "ec2:CreateVolume"
      Resource  = "*"
      Condition = { Bool = { "ec2:Encrypted" = "false" } }
    }]
  })
}

# The operator and caller roles hold no policy of any kind: aws eks get-token needs no IAM permission,
# so neither role can do anything in AWS. Who may assume them is narrowed by aws:PrincipalArn.
resource "aws_iam_role" "operator" {
  name                 = "${var.cluster_name}-operator"
  max_session_duration = 3600
  permissions_boundary = local.boundary_arn

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AssumeFromTheNamedPrincipals"
      Effect    = "Allow"
      Principal = { AWS = "arn:aws:iam::${var.aws_account_id}:root" }
      Action    = "sts:AssumeRole"
      Condition = { ArnLike = { "aws:PrincipalArn" = var.operator_trusted_principals } }
    }]
  })
}

resource "aws_iam_role" "caller" {
  name                 = "${var.cluster_name}-caller"
  max_session_duration = 3600
  permissions_boundary = local.boundary_arn

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AssumeFromTheNamedPrincipals"
      Effect    = "Allow"
      Principal = { AWS = "arn:aws:iam::${var.aws_account_id}:root" }
      Action    = "sts:AssumeRole"
      Condition = { ArnLike = { "aws:PrincipalArn" = var.caller_trusted_principals } }
    }]
  })
}
