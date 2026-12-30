# Who may act in the cluster. There is no aws-auth ConfigMap and the creator got no rights (cluster.tf),
# so these entries are all the people who get in; EKS adds the nodes' own entry. Neither sets user_name:
# drydock's identity check relies on the name EKS gives by default.

resource "aws_eks_access_entry" "operator" {
  cluster_name  = aws_eks_cluster.main.name
  principal_arn = aws_iam_role.operator.arn
}

resource "aws_eks_access_policy_association" "operator" {
  cluster_name  = aws_eks_cluster.main.name
  principal_arn = aws_iam_role.operator.arn
  policy_arn    = "arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy"

  access_scope {
    type = "cluster"
  }

  depends_on = [aws_eks_access_entry.operator]
}

# The caller authenticates and is authorised for nothing: a group that no binding names yet, and no
# access policy.
resource "aws_eks_access_entry" "caller" {
  cluster_name      = aws_eks_cluster.main.name
  principal_arn     = aws_iam_role.caller.arn
  kubernetes_groups = ["drydock-callers"]
}
