# The nodes: a locked-down launch template and two groups in one subnet.
# Run with -var-file=eks.tfvars.example. The provider is mocked, so an apply creates nothing.
mock_provider "aws" {
  # The mock invents computed values, and the provider validates ARNs, so give the ARN a valid shape.
  mock_resource "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::111122223333:role/mock"
    }
  }
}

run "the_launch_template" {
  command = plan

  assert {
    condition     = one(aws_launch_template.node.metadata_options[*].http_put_response_hop_limit) == 1
    error_message = "a pod cannot reach the instance metadata service: the hop limit is 1"
  }

  assert {
    condition     = one(aws_launch_template.node.metadata_options[*].http_tokens) == "required" && one(aws_launch_template.node.metadata_options[*].http_endpoint) == "enabled"
    error_message = "the instance metadata service answers only session tokens"
  }

  assert {
    condition     = one(flatten(aws_launch_template.node.block_device_mappings[*].ebs[*].encrypted)) == "true"
    error_message = "encrypted disks: the root volume is encrypted"
  }

  assert {
    condition     = length(aws_launch_template.node.block_device_mappings) == 1 && aws_launch_template.node.block_device_mappings[0].device_name == "/dev/xvda"
    error_message = "there is one mapping, for the root volume of the AL2023 image"
  }

  assert {
    condition     = aws_launch_template.node.block_device_mappings[0].ebs[0].volume_type == "gp3" && aws_launch_template.node.block_device_mappings[0].ebs[0].volume_size == 50 && aws_launch_template.node.block_device_mappings[0].ebs[0].delete_on_termination == "true"
    error_message = "the root volume is gp3, of 50 GiB by default, and goes with its node"
  }

  assert {
    condition     = join(",", [for s in aws_launch_template.node.tag_specifications : s.resource_type]) == "instance,volume,network-interface"
    error_message = "instances, volumes and network interfaces are tagged at launch"
  }

  assert {
    condition     = alltrue([for s in aws_launch_template.node.tag_specifications : s.tags["drydock:cluster"] == var.cluster_name && s.tags.Name == "${var.cluster_name}-node"])
    error_message = "what the template launches carries the cluster's tag and name"
  }
}

run "the_node_groups" {
  override_resource {
    target = aws_iam_role.node
    values = {
      arn = "arn:aws:iam::111122223333:role/mock-node"
    }
  }

  assert {
    condition     = aws_eks_node_group.system.node_group_name == "eks-drydock-system" && aws_eks_node_group.worker.node_group_name == "eks-drydock-worker"
    error_message = "the groups are named for the cluster"
  }

  assert {
    condition     = alltrue([for g in [aws_eks_node_group.system, aws_eks_node_group.worker] : g.cluster_name == aws_eks_cluster.main.name && g.node_role_arn == aws_iam_role.node.arn])
    error_message = "both groups are the cluster's and run as the node role"
  }

  assert {
    condition     = alltrue([for g in [aws_eks_node_group.system, aws_eks_node_group.worker] : g.version == var.kubernetes_version])
    error_message = "both groups run the cluster's Kubernetes version"
  }

  assert {
    condition     = alltrue([for g in [aws_eks_node_group.system, aws_eks_node_group.worker] : g.subnet_ids == toset([aws_subnet.private[0].id])])
    error_message = "both groups are in the first private subnet only, where the volumes are"
  }

  assert {
    condition     = alltrue([for g in [aws_eks_node_group.system, aws_eks_node_group.worker] : g.ami_type == "AL2023_ARM_64_STANDARD" && g.capacity_type == "ON_DEMAND" && join(",", g.instance_types) == "m8g.large"])
    error_message = "both groups are arm64, on demand, of m8g.large by default"
  }

  assert {
    condition     = alltrue([for g in [aws_eks_node_group.system, aws_eks_node_group.worker] : g.launch_template[0].name == aws_launch_template.node.name && g.launch_template[0].version == tostring(aws_launch_template.node.latest_version)])
    error_message = "both groups launch from the locked-down template, at its latest version"
  }

  assert {
    condition     = aws_eks_node_group.system.scaling_config[0].desired_size == 1 && aws_eks_node_group.system.scaling_config[0].min_size == 1 && aws_eks_node_group.system.scaling_config[0].max_size == 1
    error_message = "there is always exactly one system node"
  }

  assert {
    condition     = aws_eks_node_group.worker.scaling_config[0].desired_size == 1 && aws_eks_node_group.worker.scaling_config[0].min_size == 0 && aws_eks_node_group.worker.scaling_config[0].max_size == 1
    error_message = "there is one worker node by default, and never more than one"
  }

  assert {
    condition     = aws_eks_node_group.worker.labels == tomap({ "ate.dev/sandboxClass" = "gvisor" })
    error_message = "the worker carries the label Substrate selects"
  }

  assert {
    condition     = jsonencode([for t in aws_eks_node_group.worker.taint : [t.key, t.value, t.effect]]) == jsonencode([["ate.dev/sandboxClass", "gvisor", "NO_SCHEDULE"]])
    error_message = "the worker's taint keeps other pods off it"
  }

  assert {
    condition     = length(aws_eks_node_group.system.taint) == 0 && aws_eks_node_group.system.labels == null
    error_message = "the system node takes the cluster's own services"
  }

  assert {
    condition     = aws_iam_role.node.name == "eks-drydock-node" && toset([for a in aws_iam_role_policy_attachment.node : a.policy_arn]) == toset(["arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy", "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryPullOnly", "arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy"]) && alltrue([for a in aws_iam_role_policy_attachment.node : a.role == aws_iam_role.node.name])
    error_message = "the node role has exactly the three node policies"
  }

  assert {
    condition = jsondecode(aws_iam_role.node.assume_role_policy) == jsondecode(jsonencode({
      Version = "2012-10-17"
      Statement = [{
        Effect    = "Allow"
        Principal = { Service = "ec2.amazonaws.com" }
        Action    = "sts:AssumeRole"
      }]
    }))
    error_message = "only EC2 assumes the node role"
  }
}

run "no_worker_and_other_node_inputs" {
  command = plan

  variables {
    kubernetes_version   = "1.38"
    worker_nodes         = 0
    node_disk_gib        = 200
    system_instance_type = "r7g.2xlarge"
    worker_instance_type = "c7g.large"
  }

  assert {
    condition     = aws_eks_node_group.worker.scaling_config[0].desired_size == 0 && aws_eks_node_group.worker.scaling_config[0].max_size == 1 && aws_eks_node_group.system.scaling_config[0].desired_size == 1
    error_message = "worker_nodes = 0 removes the worker node and keeps the system node"
  }

  assert {
    condition     = aws_eks_cluster.main.version == "1.38" && aws_eks_node_group.system.version == "1.38" && aws_eks_node_group.worker.version == "1.38"
    error_message = "a new Kubernetes version reaches the control plane and both groups"
  }

  assert {
    condition     = aws_launch_template.node.block_device_mappings[0].ebs[0].volume_size == 200
    error_message = "the root volume follows node_disk_gib"
  }

  assert {
    condition     = join(",", aws_eks_node_group.system.instance_types) == "r7g.2xlarge" && join(",", aws_eks_node_group.worker.instance_types) == "c7g.large"
    error_message = "each group follows its own instance type"
  }
}

# One bad value of each input: every rule listed must refuse it.
run "bad_node_inputs_are_refused" {
  command = plan

  variables {
    worker_nodes         = 2
    node_disk_gib        = 19
    system_instance_type = "M8G.LARGE"
    worker_instance_type = "m8g"
  }

  expect_failures = [var.worker_nodes, var.node_disk_gib, var.system_instance_type, var.worker_instance_type]
}

run "more_bad_node_inputs_are_refused" {
  command = plan

  variables {
    worker_nodes         = -1
    node_disk_gib        = 201
    system_instance_type = "m8g.large;"
    worker_instance_type = ""
  }

  expect_failures = [var.worker_nodes, var.node_disk_gib, var.system_instance_type, var.worker_instance_type]
}
