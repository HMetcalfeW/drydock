# Two node groups of one node each at most, from one launch template. While EKS updates a group, it may run up
# to two more nodes in it (docs/eks.md, "What is billed"). system runs the cluster's services;
# worker runs sandboxes, carries the label and taint Substrate selects, and can be scaled to 0.

resource "aws_iam_role" "node" {
  name                 = "${var.cluster_name}-node"
  permissions_boundary = local.boundary_arn

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "ec2.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

# What a node needs to join the cluster, pull images and give pods their addresses.
resource "aws_iam_role_policy_attachment" "node" {
  for_each = toset([
    "arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
    "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryPullOnly",
    "arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
  ])

  role       = aws_iam_role.node.name
  policy_arn = each.value
}

resource "aws_launch_template" "node" {
  name = "${var.cluster_name}-node"

  # A pod on the node cannot reach the instance metadata service, and so cannot take the node's role:
  # one hop ends at the node, and only session tokens are answered.
  metadata_options {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
  }

  # The AL2023 image's root volume.
  block_device_mappings {
    device_name = "/dev/xvda"

    ebs {
      encrypted             = "true"
      volume_type           = "gp3"
      volume_size           = var.node_disk_gib
      delete_on_termination = "true"
    }
  }

  # default_tags reaches the template, not what is launched from it, so those are tagged here.
  dynamic "tag_specifications" {
    for_each = ["instance", "volume", "network-interface"]

    content {
      resource_type = tag_specifications.value
      tags          = { Name = "${var.cluster_name}-node", "drydock:cluster" = var.cluster_name }
    }
  }
}

# Both groups use the first private subnet only: an EBS volume lives in one zone, and a node in another
# zone could not mount it. Each waits for its network add-ons and its route out, without which a node
# cannot join. Each takes the Kubernetes version that the module gives the cluster, so an upgrade reaches the
# control plane first and then the nodes.
resource "aws_eks_node_group" "system" {
  cluster_name    = aws_eks_cluster.main.name
  version         = aws_eks_cluster.main.version
  node_group_name = "${var.cluster_name}-system"
  node_role_arn   = aws_iam_role.node.arn
  subnet_ids      = [aws_subnet.private[0].id]
  ami_type        = "AL2023_ARM_64_STANDARD"
  capacity_type   = "ON_DEMAND"
  instance_types  = [var.system_instance_type]

  scaling_config {
    desired_size = 1
    min_size     = 1
    max_size     = 1
  }

  launch_template {
    name    = aws_launch_template.node.name
    version = aws_launch_template.node.latest_version
  }

  depends_on = [
    aws_eks_addon.vpc_cni,
    aws_eks_addon.kube_proxy,
    aws_iam_role_policy_attachment.node,
    aws_route.private,
    aws_route_table_association.private,
  ]
}

resource "aws_eks_node_group" "worker" {
  cluster_name    = aws_eks_cluster.main.name
  version         = aws_eks_cluster.main.version
  node_group_name = "${var.cluster_name}-worker"
  node_role_arn   = aws_iam_role.node.arn
  subnet_ids      = [aws_subnet.private[0].id]
  ami_type        = "AL2023_ARM_64_STANDARD"
  capacity_type   = "ON_DEMAND"
  instance_types  = [var.worker_instance_type]

  labels = { "ate.dev/sandboxClass" = "gvisor" }

  taint {
    key    = "ate.dev/sandboxClass"
    value  = "gvisor"
    effect = "NO_SCHEDULE"
  }

  scaling_config {
    desired_size = var.worker_nodes
    min_size     = 0
    max_size     = 1
  }

  launch_template {
    name    = aws_launch_template.node.name
    version = aws_launch_template.node.latest_version
  }

  depends_on = [
    aws_eks_addon.vpc_cni,
    aws_eks_addon.kube_proxy,
    aws_iam_role_policy_attachment.node,
    aws_route.private,
    aws_route_table_association.private,
  ]
}
