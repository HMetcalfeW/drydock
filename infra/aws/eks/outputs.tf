output "cluster_name" {
  description = "The cluster's name."
  value       = aws_eks_cluster.main.name
}

output "region" {
  description = "The Region of the cluster."
  value       = var.region
}

output "api_server" {
  description = "The address of the Kubernetes API server."
  value       = aws_eks_cluster.main.endpoint
}

output "vpc_id" {
  description = "The cluster's VPC."
  value       = aws_vpc.main.id
}

# The values a trust file of the eks form takes, ready to paste. api_ca_sha256 is the digest of the
# certificate authority's decoded bytes, as hack/existing-admin.sh computes it. Nothing here is secret:
# a role is assumed with the operator's own sign-in. A cluster has one certificate authority; the list
# comprehension makes an output null, not an error, while none is reported.
output "trust" {
  description = "The operator's trust values, as JSON."
  value = one([for ca in aws_eks_cluster.main.certificate_authority : jsonencode({
    api_server    = aws_eks_cluster.main.endpoint
    api_ca_sha256 = sha256(base64decode(ca.data))
    eks = {
      cluster_name               = aws_eks_cluster.main.name
      region                     = var.region
      role_arn                   = aws_iam_role.operator.arn
      aws_profile                = var.operator_aws_profile
      certificate_authority_data = ca.data
    }
  })])
}

output "caller_trust" {
  description = "A caller's trust values, as JSON."
  value = one([for ca in aws_eks_cluster.main.certificate_authority : jsonencode({
    api_server    = aws_eks_cluster.main.endpoint
    api_ca_sha256 = sha256(base64decode(ca.data))
    eks = {
      cluster_name               = aws_eks_cluster.main.name
      region                     = var.region
      role_arn                   = aws_iam_role.caller.arn
      aws_profile                = var.caller_aws_profile
      certificate_authority_data = ca.data
    }
  })])
}
