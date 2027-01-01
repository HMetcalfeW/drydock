# Run drydock on Amazon EKS

This page takes you from nothing to drydock installed on Amazon EKS, and back to nothing. The module
`infra/aws/eks` makes the cluster. drydock's scripts sign in to it with your own AWS profile through the `aws`
command. No long-lived credential is stored, and you give the scripts no kubeconfig.

If you already have an EKS cluster, start at [Write the trust file](#write-the-trust-file).

**This has not been run on AWS.** Read [What was verified and what was not](#what-was-verified-and-what-was-not)
first. It costs money while the cluster exists: see [What is billed](#what-is-billed).

Following it gives you drydock installed with its `mock` model. No drydock command can ask an agent anything off
kind yet: see [What does not work off kind](#what-does-not-work-off-kind).

## What was verified and what was not

Checked without an AWS account:

- The module passes `tofu validate`, tflint and `tofu test` with a mocked AWS provider.
- The scripts' checks and refusals have tests, with stand-ins for `aws`, `kubectl` and the cluster.
- The pinned charts, rendered without a cluster: with the EKS kagent config, the sandbox worker pool selects the
  worker node and tolerates its taint, and Substrate's node agent tolerates the taint too.
- The source of the pinned AWS provider: it tags the new VPC's default security group before it removes that
  group's rules. The provisioner policy relies on this order.

**Not checked:**

- Nobody has applied the module to a real AWS account, and `make eks-scan` has not run against one.
- The two IAM policies below have never been used. They were written from the module's resources, and their actions,
  resources and conditions were compared with AWS's service authorization reference. The first real apply is their
  first real use, and a missing right can stop it. Expect an `AccessDenied` or two, and read each one before you widen
  anything. The likeliest is `ec2:RunInstances` when EKS makes a node group: AWS does not document what that check
  asks for.
- No script has signed in to a real cluster.
- `make eks-setup`, `make install`, `make gateway` and `make profile` have not run on EKS. So it is not known
  that the pods start, that volumes are made, or that the network blocks what a NetworkPolicy forbids.
- The add-on settings, the line added to CoreDNS among them.
- Encrypted volumes under the boundary. The volumes use the account's AWS managed EBS key, and the boundary allows no
  `kms:` action. AWS says that every principal in the account may use that key, but not whether a boundary limits it.
  If it does, no error is likely to name KMS: AWS checks the key after it has accepted the volume, and then the volume
  disappears. The volume claims stay `Pending` with a timeout or `InvalidVolume.NotFound` ("does not exist"). Then add
  the statements under [the boundary](#the-boundary-drydockeksboundary). The cluster is billed while the claims wait.
- The certificate APIs that Agent Substrate needs, `PodCertificateRequest` and `ClusterTrustBundle`. Kubernetes has
  them generally available and on by default from 1.37, and drydock's kind cluster runs Substrate on that default. AWS
  says that EKS [supports all generally available features](https://docs.aws.amazon.com/eks/latest/userguide/kubernetes-versions.html)
  of the Kubernetes API, but names neither of these.
- An upgrade of Kubernetes, of the node images or of the add-ons.
- Pushing the mock image to Amazon ECR, and the steps that remove everything.

## What the module makes

- A VPC with two private subnets and one public subnet, one NAT gateway with one Elastic IP, and an S3 endpoint.
- An EKS cluster whose API endpoint is public for the addresses you list, and private inside the VPC.
- Two managed node groups of one arm64 node each, `m8g.large` by default: a system node, and a worker node for
  sandboxes. The worker node carries the label and the taint `ate.dev/sandboxClass=gvisor`.
- Five IAM roles named `<cluster-name>-cluster`, `-node`, `-ebs-csi`, `-operator` and `-caller`, all under a
  permissions boundary. The operator role is the cluster's administrator. The caller role has no rights yet.
- The add-ons for pod networking, DNS, kube-proxy, Pod Identity and EBS volumes, and a CloudWatch log group for
  the control plane's logs.

The default cluster name is `eks-drydock`. The module's settings and their limits are in
[`variables.tf`](../infra/aws/eks/variables.tf).

## What you need

For both ways:

- This repository, and `make tools` run once in it.
- The AWS CLI, 2.9.0 or newer, in `/opt/homebrew/bin`, `/usr/local/bin` or `/usr/bin`, and a profile you can sign
  in with. This page calls the profile `drydock`.
- That profile in `~/.aws/config`. drydock's scripts do not read `~/.aws/credentials`, where `aws configure` puts
  access keys, so a profile that exists only there is not seen. If your profile keeps its keys there, move them to
  its `[profile <name>]` section in `~/.aws/config`. That file then holds a secret: set its mode to 600, and keep it
  out of a dotfiles repository.
- No AWS CLI alias that replaces the `eks` command. The scripts refuse an alias file (`~/.aws/cli/alias`) that does.
- Network access from your computer to the cluster's API endpoint.

For the module:

- An AWS account, and someone with administrator rights in it for one step: making two IAM policies.
- Room in the region for 4 vCPUs of on-demand standard instances, one Elastic IP and one VPC. An update of a node
  group needs room for more, see [What is billed](#what-is-billed).
- The account's default EBS encryption key should be the AWS managed one. Neither policy grants a key of yours.
- Docker, only if you push the mock image yourself.

For a cluster you already have:

- Kubernetes 1.37 or newer.
- An IAM role that your profile may assume, and an EKS access entry that gives this role administrator rights in
  the cluster. Leave the access entry's user name at its default: the scripts expect the cluster to report the
  role itself.
- A node with the label `ate.dev/sandboxClass=gvisor`, for the sandbox workers. To keep other pods off it, give
  it the taint `ate.dev/sandboxClass=gvisor:NoSchedule` too.
- A network that enforces NetworkPolicy, and one default StorageClass. `make eks-setup` makes an EBS one, which
  needs the EBS CSI driver. `make cluster-check` reports the node label, the network setting and the class.
- The module uses arm64 nodes. Other nodes have not been tried on EKS.

## What is billed

While the cluster exists, AWS bills you for:

- the EKS control plane, by the hour;
- the EC2 nodes and their root volumes (50 GiB each by default). While EKS updates a node group, for example after
  you change `node_disk_gib` or `kubernetes_version`, it may run up to two more nodes in that group. Either change
  updates both groups, so up to four more nodes: 12 vCPUs in all with the default instance type. They are billed until the update ends, and they
  count against your vCPU quota;
- the NAT gateway, by the hour and by the data through it;
- its public IPv4 address;
- the two EBS volumes that drydock's volume claims make;
- the control plane's logs in CloudWatch Logs;
- data transfer, and image storage if you make an ECR repository.

Prices change, so this page gives none. See AWS's pricing for
[EKS](https://aws.amazon.com/eks/pricing/), [EC2](https://aws.amazon.com/ec2/pricing/on-demand/),
[EBS](https://aws.amazon.com/ebs/pricing/), [NAT gateways and public addresses](https://aws.amazon.com/vpc/pricing/)
and [CloudWatch](https://aws.amazon.com/cloudwatch/pricing/).

Billing ends when the resources are gone. `make eks-down` removes them, and `make eks-scan` says what is left.
See [Remove everything](#remove-everything).

## Make the two IAM policies

An administrator does this once, by hand. In both policies replace `<account-id>`, `<region>` and
`<cluster-name>` (`eks-drydock` unless you change it). Do not save the filled-in copies in the repository.
Neither policy has been used yet: the first real apply is their first real use.

1. **The boundary.** Make a customer managed policy named `DrydockEksBoundary`. The module cannot make a role
   without it.
2. **The provisioner.** Add it, as an inline policy named `DrydockEksProvisioner`, to the role you sign in
   with, or make it the inline policy of an IAM Identity Center permission set. It is too long for a managed
   policy, which holds 6,144 characters. All inline policies of one role together hold 10,240.

This page calls the sign-in role `drydock-provisioner`, as `eks.tfvars.example` does.

Read both before you make them. Two things matter:

- The provisioner policy may change every IAM role that is named `<cluster-name>-*` and is under the boundary,
  including who may assume it. So whoever holds the policy can make themselves the cluster's administrator. It
  cannot change a role that has no such boundary, or give it one.
- Do not give your sign-in role a name that starts with the cluster name and a hyphen: the policy would let it
  change itself. If it is not named `drydock-provisioner`, add its ARN to the last statement.

The module and the leftover scan refuse the cluster name `drydock` and every name that starts with `drydock-`, with
or without the [Bedrock setup](aws-bootstrap.md) of drydock. Such a cluster's roles would be named `drydock-*`. That
setup's `DrydockProvisioner` policy covers every role of that name, so its holder could change who may assume them,
the operator role included. If you already made a cluster with such a name, destroy it and scan for
leftovers from the checkout that made it, before you update.

### The provisioner (`DrydockEksProvisioner`)

It may make, change and remove what the module makes, read what the leftover scan reads, and assume the
cluster's operator and caller roles.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Sid": "ReadsWithoutAResource", "Effect": "Allow",
     "Action": ["sts:GetCallerIdentity", "ec2:DescribeRegions", "tag:GetResources",
                "logs:DescribeLogGroups", "autoscaling:DescribeAutoScalingGroups"],
     "Resource": "*"},
    {"Sid": "ReadCluster", "Effect": "Allow", "Action": "eks:DescribeCluster",
     "Resource": "arn:aws:eks:*:<account-id>:cluster/<cluster-name>"},
    {"Sid": "ReadNetwork", "Effect": "Allow",
     "Action": ["ec2:DescribeVpcs", "ec2:DescribeSubnets", "ec2:DescribeSecurityGroups",
                "ec2:DescribeSecurityGroupRules",
                "ec2:DescribeNetworkAcls", "ec2:DescribeRouteTables", "ec2:DescribeInternetGateways",
                "ec2:DescribeAddresses", "ec2:DescribeAddressesAttribute", "ec2:DescribeNatGateways",
                "ec2:DescribeVpcEndpoints", "ec2:DescribePrefixLists", "ec2:DescribeNetworkInterfaces",
                "ec2:DescribeLaunchTemplates", "ec2:DescribeLaunchTemplateVersions",
                "ec2:DescribeInstanceTypes"],
     "Resource": "*",
     "Condition": {"StringEquals": {"aws:RequestedRegion": "<region>"}}},
    {"Sid": "CreateTagged", "Effect": "Allow",
     "Action": ["ec2:CreateVpc", "ec2:CreateSubnet", "ec2:CreateInternetGateway", "ec2:AllocateAddress",
                "ec2:CreateNatGateway", "ec2:CreateRouteTable", "ec2:CreateVpcEndpoint",
                "ec2:CreateLaunchTemplate"],
     "Resource": "arn:aws:ec2:<region>:<account-id>:*",
     "Condition": {"StringEquals": {"aws:RequestTag/drydock:cluster": "<cluster-name>"}}},
    {"Sid": "ChangeTagged", "Effect": "Allow",
     "Action": ["ec2:CreateSubnet", "ec2:CreateNatGateway", "ec2:CreateRouteTable",
                "ec2:CreateVpcEndpoint", "ec2:DeleteVpc", "ec2:DescribeVpcAttribute",
                "ec2:ModifyVpcAttribute", "ec2:DeleteSubnet",
                "ec2:ModifySubnetAttribute", "ec2:AttachInternetGateway", "ec2:DetachInternetGateway",
                "ec2:DeleteInternetGateway", "ec2:ReleaseAddress", "ec2:DisassociateAddress",
                "ec2:DeleteNatGateway", "ec2:DeleteRouteTable", "ec2:AssociateRouteTable",
                "ec2:DisassociateRouteTable", "ec2:ReplaceRouteTableAssociation", "ec2:CreateRoute",
                "ec2:ReplaceRoute", "ec2:DeleteRoute", "ec2:ModifyVpcEndpoint",
                "ec2:DeleteVpcEndpoints", "ec2:RevokeSecurityGroupIngress",
                "ec2:RevokeSecurityGroupEgress", "ec2:CreateLaunchTemplateVersion",
                "ec2:ModifyLaunchTemplate", "ec2:DeleteLaunchTemplate", "ec2:CreateTags",
                "ec2:DeleteTags", "ec2:RunInstances"],
     "Resource": "arn:aws:ec2:<region>:<account-id>:*",
     "Condition": {"StringEquals": {"aws:ResourceTag/drydock:cluster": "<cluster-name>"}}},
    {"Sid": "TagAtCreate", "Effect": "Allow", "Action": "ec2:CreateTags",
     "Resource": "arn:aws:ec2:<region>:<account-id>:*",
     "Condition": {"StringEquals": {"ec2:CreateAction": [
       "CreateVpc", "CreateSubnet", "CreateInternetGateway", "AllocateAddress", "CreateNatGateway",
       "CreateRouteTable", "CreateVpcEndpoint", "CreateLaunchTemplate", "RunInstances"]}}},
    {"Sid": "TagDefaultGroup", "Effect": "Allow", "Action": "ec2:CreateTags",
     "Resource": "arn:aws:ec2:<region>:<account-id>:security-group/*",
     "Condition": {"StringEquals": {"aws:RequestTag/drydock:cluster": "<cluster-name>"}}},
    {"Sid": "DetachOurAddress", "Effect": "Allow", "Action": "ec2:DisassociateAddress",
     "Resource": "arn:aws:ec2:<region>:<account-id>:network-interface/*"},
    {"Sid": "NodeGroupLaunchCheck", "Effect": "Allow", "Action": "ec2:RunInstances",
     "Resource": ["arn:aws:ec2:<region>:<account-id>:instance/*",
                  "arn:aws:ec2:<region>:<account-id>:volume/*",
                  "arn:aws:ec2:<region>:<account-id>:network-interface/*",
                  "arn:aws:ec2:<region>::image/*",
                  "arn:aws:ec2:<region>::snapshot/*"],
     "Condition": {"ArnLike": {"ec2:LaunchTemplate":
       "arn:aws:ec2:<region>:<account-id>:launch-template/*"}}},
    {"Sid": "NodeGroupLaunchGroup", "Effect": "Allow", "Action": "ec2:RunInstances",
     "Resource": "arn:aws:ec2:<region>:<account-id>:security-group/*",
     "Condition": {"StringEquals": {"aws:ResourceTag/aws:eks:cluster-name": "<cluster-name>"},
                   "ArnLike": {"ec2:LaunchTemplate":
                     "arn:aws:ec2:<region>:<account-id>:launch-template/*"}}},
    {"Sid": "NeverLaunchFromYourOwnDisks", "Effect": "Deny", "Action": "ec2:RunInstances",
     "Resource": ["arn:aws:ec2:<region>::image/*", "arn:aws:ec2:<region>::snapshot/*"],
     "Condition": {"StringEquals": {"ec2:Owner": "<account-id>"}}},
    {"Sid": "CreateClusterTagged", "Effect": "Allow", "Action": "eks:CreateCluster", "Resource": "*",
     "Condition": {"StringEquals": {"aws:RequestTag/drydock:cluster": "<cluster-name>",
                                    "aws:RequestedRegion": "<region>"}}},
    {"Sid": "Cluster", "Effect": "Allow",
     "Action": ["eks:DeleteCluster", "eks:UpdateClusterConfig",
                "eks:UpdateClusterVersion", "eks:DescribeUpdate", "eks:CreateNodegroup",
                "eks:DescribeNodegroup", "eks:UpdateNodegroupConfig", "eks:UpdateNodegroupVersion",
                "eks:DeleteNodegroup", "eks:CreateAddon", "eks:DescribeAddon", "eks:UpdateAddon",
                "eks:DeleteAddon", "eks:CreatePodIdentityAssociation",
                "eks:DescribePodIdentityAssociation", "eks:UpdatePodIdentityAssociation",
                "eks:DeletePodIdentityAssociation", "eks:ListPodIdentityAssociations",
                "eks:DescribeAccessEntry", "eks:UpdateAccessEntry", "eks:DeleteAccessEntry",
                "eks:ListAssociatedAccessPolicies", "eks:DisassociateAccessPolicy", "eks:TagResource",
                "eks:UntagResource", "eks:ListTagsForResource"],
     "Resource": ["arn:aws:eks:<region>:<account-id>:cluster/<cluster-name>",
                  "arn:aws:eks:<region>:<account-id>:nodegroup/<cluster-name>/*",
                  "arn:aws:eks:<region>:<account-id>:addon/<cluster-name>/*",
                  "arn:aws:eks:<region>:<account-id>:access-entry/<cluster-name>/*",
                  "arn:aws:eks:<region>:<account-id>:podidentityassociation/<cluster-name>/*"]},
    {"Sid": "EntriesForTwoRoles", "Effect": "Allow", "Action": "eks:CreateAccessEntry",
     "Resource": "arn:aws:eks:<region>:<account-id>:cluster/<cluster-name>",
     "Condition": {"ArnEquals": {"eks:principalArn": [
       "arn:aws:iam::<account-id>:role/<cluster-name>-operator",
       "arn:aws:iam::<account-id>:role/<cluster-name>-caller"]}}},
    {"Sid": "ClusterAdminPolicyOnly", "Effect": "Allow", "Action": "eks:AssociateAccessPolicy",
     "Resource": "arn:aws:eks:<region>:<account-id>:access-entry/<cluster-name>/*",
     "Condition": {"ArnEquals": {"eks:policyArn":
       "arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy"}}},
    {"Sid": "ClusterLogGroup", "Effect": "Allow",
     "Action": ["logs:CreateLogGroup", "logs:PutRetentionPolicy", "logs:DeleteLogGroup",
                "logs:ListTagsForResource", "logs:TagResource", "logs:UntagResource"],
     "Resource": ["arn:aws:logs:<region>:<account-id>:log-group:/aws/eks/<cluster-name>/cluster",
                  "arn:aws:logs:<region>:<account-id>:log-group:/aws/eks/<cluster-name>/cluster:*"]},
    {"Sid": "Roles", "Effect": "Allow",
     "Action": ["iam:GetRole", "iam:ListRolePolicies", "iam:ListAttachedRolePolicies",
                "iam:ListInstanceProfilesForRole", "iam:ListRoleTags", "iam:GetRolePolicy",
                "iam:TagRole", "iam:UntagRole"],
     "Resource": "arn:aws:iam::<account-id>:role/<cluster-name>-*"},
    {"Sid": "RolesOnlyUnderTheBoundary", "Effect": "Allow",
     "Action": ["iam:CreateRole", "iam:UpdateRole", "iam:UpdateAssumeRolePolicy", "iam:DeleteRole",
                "iam:PutRolePolicy", "iam:DeleteRolePolicy"],
     "Resource": "arn:aws:iam::<account-id>:role/<cluster-name>-*",
     "Condition": {"ArnEquals": {"iam:PermissionsBoundary":
       "arn:aws:iam::<account-id>:policy/DrydockEksBoundary"}}},
    {"Sid": "OnlyTheModulesPolicies", "Effect": "Allow",
     "Action": ["iam:AttachRolePolicy", "iam:DetachRolePolicy"],
     "Resource": "arn:aws:iam::<account-id>:role/<cluster-name>-*",
     "Condition": {"ArnEquals": {
       "iam:PermissionsBoundary": "arn:aws:iam::<account-id>:policy/DrydockEksBoundary",
       "iam:PolicyARN": [
         "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy",
         "arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
         "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryPullOnly",
         "arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
         "arn:aws:iam::aws:policy/AmazonEBSCSIDriverPolicyV2"]}}},
    {"Sid": "PassServiceRoles", "Effect": "Allow", "Action": "iam:PassRole",
     "Resource": ["arn:aws:iam::<account-id>:role/<cluster-name>-cluster",
                  "arn:aws:iam::<account-id>:role/<cluster-name>-node",
                  "arn:aws:iam::<account-id>:role/<cluster-name>-ebs-csi"],
     "Condition": {"StringEquals": {"iam:PassedToService":
       ["eks.amazonaws.com", "ec2.amazonaws.com", "pods.eks.amazonaws.com"]}}},
    {"Sid": "ServiceLinkedRoles", "Effect": "Allow", "Action": "iam:CreateServiceLinkedRole",
     "Resource": ["arn:aws:iam::<account-id>:role/aws-service-role/eks.amazonaws.com/*",
                  "arn:aws:iam::<account-id>:role/aws-service-role/eks-nodegroup.amazonaws.com/*",
                  "arn:aws:iam::<account-id>:role/aws-service-role/autoscaling.amazonaws.com/*"],
     "Condition": {"StringEquals": {"iam:AWSServiceName":
       ["eks.amazonaws.com", "eks-nodegroup.amazonaws.com", "autoscaling.amazonaws.com"]}}},
    {"Sid": "ReadServiceLinkedRoles", "Effect": "Allow", "Action": "iam:GetRole",
     "Resource": [
       "arn:aws:iam::<account-id>:role/aws-service-role/eks.amazonaws.com/AWSServiceRoleForAmazonEKS",
       "arn:aws:iam::<account-id>:role/aws-service-role/eks-nodegroup.amazonaws.com/AWSServiceRoleForAmazonEKSNodegroup",
       "arn:aws:iam::<account-id>:role/aws-service-role/autoscaling.amazonaws.com/AWSServiceRoleForAutoScaling"]},
    {"Sid": "AssumeClusterRoles", "Effect": "Allow", "Action": "sts:AssumeRole",
     "Resource": ["arn:aws:iam::<account-id>:role/<cluster-name>-operator",
                  "arn:aws:iam::<account-id>:role/<cluster-name>-caller"]},
    {"Sid": "NeverItselfOrTheBoundary", "Effect": "Deny", "Action": "iam:*",
     "Resource": ["arn:aws:iam::<account-id>:role/drydock-provisioner",
                  "arn:aws:iam::<account-id>:policy/DrydockEksBoundary"]}
  ]
}
```

These limits are weaker than they look:

- Whoever holds the policy can do all that the boundary allows: they can write a policy for the operator role and
  assume it. In the cluster's region that includes changing network interfaces, reading any instance's settings and
  startup script, and pulling images from any ECR repository.
- `TagDefaultGroup` lets them put the cluster's tag on any security group of the region, then remove its rules or
  start an instance in it. It is there because the new VPC's default group has no tag until the module tags it. Delete
  the statement after the first apply that succeeds, and put it back before you make the cluster again.
- With a launch template that carries the cluster's tag, they may start instances with settings of their own in the
  cluster's subnets. EKS asks for this right when it makes a node group. The policy refuses images and snapshots that
  your own account owns, so such an instance cannot read a copy of your disks.
- `DetachOurAddress` may let them detach the Elastic IP of another workload in the region.
- The cluster that they may make must carry the cluster's tag, but IAM cannot hold it to the name.
- `eks:DescribeCluster` is allowed in every region, for the leftover scan.

### The boundary (`DrydockEksBoundary`)

A boundary grants nothing. It is the most that the module's five roles can ever do, whatever is attached to
them. It allows no IAM or STS action, no snapshot, no copy of a volume and no load balancer: a Service of type
LoadBalancer will not work.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Sid": "Reads", "Effect": "Allow",
     "Action": ["ec2:Describe*", "ec2:GetAwsNetworkPerformanceData",
                "autoscaling:DescribeAutoScalingGroups"],
     "Resource": "*",
     "Condition": {"StringEquals": {"aws:RequestedRegion": "<region>"}}},
    {"Sid": "NodeAndDriverSignIn", "Effect": "Allow",
     "Action": ["eks:DescribeCluster", "eks-auth:AssumeRoleForPodIdentity"],
     "Resource": "arn:aws:eks:<region>:<account-id>:cluster/<cluster-name>"},
    {"Sid": "RegistryToken", "Effect": "Allow", "Action": "ecr:GetAuthorizationToken",
     "Resource": "*"},
    {"Sid": "PullImages", "Effect": "Allow",
     "Action": ["ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer",
                "ecr:BatchImportUpstreamImage"],
     "Resource": "arn:aws:ecr:<region>:*:repository/*"},
    {"Sid": "PodNetwork", "Effect": "Allow",
     "Action": ["ec2:AssignPrivateIpAddresses", "ec2:UnassignPrivateIpAddresses",
                "ec2:AttachNetworkInterface", "ec2:DetachNetworkInterface",
                "ec2:CreateNetworkInterface", "ec2:DeleteNetworkInterface",
                "ec2:ModifyNetworkInterfaceAttribute"],
     "Resource": "arn:aws:ec2:<region>:<account-id>:*"},
    {"Sid": "TagPodNetwork", "Effect": "Allow", "Action": ["ec2:CreateTags", "ec2:DeleteTags"],
     "Resource": "arn:aws:ec2:<region>:<account-id>:network-interface/*"},
    {"Sid": "TagClusterNodes", "Effect": "Allow", "Action": "ec2:CreateTags",
     "Resource": "arn:aws:ec2:<region>:<account-id>:instance/*",
     "Condition": {"StringEquals": {"aws:ResourceTag/drydock:cluster": "<cluster-name>"},
                   "ForAnyValue:StringLike": {"aws:TagKeys": "kubernetes.io/cluster/*"}}},
    {"Sid": "CreateClusterVolumes", "Effect": "Allow", "Action": "ec2:CreateVolume",
     "Resource": "arn:aws:ec2:<region>:<account-id>:volume/*",
     "Condition": {"StringEquals": {"aws:RequestTag/drydock:cluster": "<cluster-name>"}}},
    {"Sid": "TagNewVolumes", "Effect": "Allow", "Action": "ec2:CreateTags",
     "Resource": "arn:aws:ec2:<region>:<account-id>:volume/*",
     "Condition": {"StringEquals": {"ec2:CreateAction": "CreateVolume"}}},
    {"Sid": "UseClusterVolumes", "Effect": "Allow",
     "Action": ["ec2:AttachVolume", "ec2:DetachVolume", "ec2:ModifyVolume", "ec2:DeleteVolume"],
     "Resource": ["arn:aws:ec2:<region>:<account-id>:volume/*",
                  "arn:aws:ec2:<region>:<account-id>:instance/*"],
     "Condition": {"StringEquals": {"aws:ResourceTag/drydock:cluster": "<cluster-name>"}}}
  ]
}
```

If volume claims fail on encryption (see [what was not checked](#what-was-verified-and-what-was-not)), add
the two statements below. Like the rest of the boundary they grant nothing by themselves. They name one key, the
account's AWS managed EBS key in the cluster's region. Every region has its own, so an administrator prints its ID
with the cluster's region:

```sh
aws kms describe-key --key-id alias/aws/ebs --query KeyMetadata.KeyId --output text \
  --region <region> --profile <admin profile>
```

```json
{"Sid": "EncryptVolumes", "Effect": "Allow",
 "Action": ["kms:Decrypt", "kms:DescribeKey", "kms:GenerateDataKeyWithoutPlaintext", "kms:ReEncrypt*"],
 "Resource": "arn:aws:kms:<region>:<account-id>:key/<key-id>"},
{"Sid": "GrantVolumeKey", "Effect": "Allow", "Action": "kms:CreateGrant",
 "Resource": "arn:aws:kms:<region>:<account-id>:key/<key-id>",
 "Condition": {"Bool": {"kms:GrantIsForAWSResource": "true"}}}
```

### Why some actions are on every resource

| Action on `*` | Why it is not narrower |
|---|---|
| `sts:GetCallerIdentity` | It takes no resource |
| `ec2:DescribeRegions` | It takes no resource. The leftover scan needs it before it knows the regions |
| `tag:GetResources`, `logs:DescribeLogGroups`, `autoscaling:DescribeAutoScalingGroups` | These list calls take no resource, and the scan asks every region |
| `ec2:DescribeVpcs`, `ec2:DescribeSubnets`, `ec2:DescribeNetworkInterfaces` | These read calls take no resource. Held to one region |
| `ec2:DescribeSecurityGroups`, `ec2:DescribeSecurityGroupRules`, `ec2:DescribeNetworkAcls`, `ec2:DescribeRouteTables` | The same |
| `ec2:DescribeInternetGateways`, `ec2:DescribeAddresses`, `ec2:DescribeAddressesAttribute`, `ec2:DescribeNatGateways` | The same |
| `ec2:DescribeVpcEndpoints`, `ec2:DescribePrefixLists`, `ec2:DescribeInstanceTypes` | The same |
| `ec2:DescribeLaunchTemplates`, `ec2:DescribeLaunchTemplateVersions` | The same |
| `ec2:Describe*` (boundary) | A ceiling over the reads of AWS's managed policies, which change. Held to one region |
| `ec2:GetAwsNetworkPerformanceData` (boundary) | It takes no resource. The volume driver's managed policy has it |
| `eks:CreateCluster` | It takes no resource. Held to one region and to the cluster's tag |
| `ecr:GetAuthorizationToken` | It takes no resource |

## Write eks.tfvars

The module's inputs hold your account ID and your addresses, so they live outside the repository:

```sh
mkdir -p ~/.config/drydock
chmod 700 ~/.config/drydock
cp -n infra/aws/eks/eks.tfvars.example ~/.config/drydock/eks.tfvars
chmod 600 ~/.config/drydock/eks.tfvars
```

Edit the copy and replace every value. [The example](../infra/aws/eks/eks.tfvars.example) explains each one.

- `api_allowed_cidrs` must contain your public address, for example as a `/32`. When your address changes, edit
  the file and apply again.
- `operator_trusted_principals` names the roles that may become the cluster's administrator. Give the ARN of
  your sign-in role. For an IAM Identity Center role, give its whole ARN with its path; `*` may stand for the
  end of the name.
- Write `aws_account_id`, `region` and, if you set it, `cluster_name` each on a line of its own. The leftover
  scan reads them from this file. Write comments with `#`: the scan refuses a file that holds a `/*` comment, a `<<`
  string, a `{` or a byte order mark.

## Plan and apply

Sign in, then make a plan and apply it:

```sh
aws sso login --profile drydock
AWS_PROFILE=drydock make eks-plan
AWS_PROFILE=drydock make eks-up
```

Read the plan before you apply it. `eks-up` applies only the saved plan, and asks on the terminal for the sha256
that `eks-plan` printed. A saved plan is used once. If `eks-up` fails, make a new plan: it starts from what
already exists. Both run the module as committed, so a changed or untracked file in it is refused.

The state is in `~/.config/drydock/eks/`. Keep it. Without it, the module cannot remove what it made.

## Write the trust file

The scripts learn about your cluster from a trust file. For `DRYDOCK_PLATFORM=existing` it is
`~/.config/drydock/cluster-trust.json`. It must be yours, a regular file with mode 0600, outside every git
repository. If the directory is not there yet, make it: `mkdir -p ~/.config/drydock && chmod 700 ~/.config/drydock`.

If the module made the cluster, print the file:

```sh
(umask 077 && AWS_PROFILE=drydock hack/aws.sh eks output trust >~/.config/drydock/cluster-trust.json.new) &&
  mv ~/.config/drydock/cluster-trust.json.new ~/.config/drydock/cluster-trust.json
```

For a cluster you already have, write it yourself:

```json
{
  "api_server": "https://<32 hex characters>.<two to four characters>.<region>.eks.amazonaws.com",
  "api_ca_sha256": "<sha256 of the decoded certificate authority data, 64 lowercase hex characters>",
  "eks": {
    "cluster_name": "<cluster name>",
    "region": "<region>",
    "role_arn": "arn:aws:iam::<account ID>:role/<role name>",
    "aws_profile": "<your AWS profile>",
    "certificate_authority_data": "<the cluster's certificate authority data, base64>"
  }
}
```

`aws eks describe-cluster` prints the endpoint and the certificate authority data. The `eks` object takes exactly
those five keys, and all are required. A cluster name is 1 to 100 characters: a letter or digit first, then
letters, digits, hyphens and underscores. The role must have no path. Only endpoints and role ARNs of the forms
shown work, so clusters in the China and GovCloud partitions are refused.

Leave `DRYDOCK_KUBECONFIG` unset. A trust file with an `eks` object and a kubeconfig together are refused.

## Check the sign-in

```sh
DRYDOCK_PLATFORM=existing make cluster-check
```

Set `DRYDOCK_PLATFORM` in front of each command, as here. Do not export it: the `eks-plan`, `eks-up`,
`eks-plan-destroy`, `eks-down` and `eks-scan` targets refuse to run while it is `existing`.

It changes nothing. [What `make cluster-check` says about your cluster](deployment.md#what-make-cluster-check-says-about-your-cluster)
explains the last lines of its answer.

Before any other request, every script that uses the cluster asks it who you are (`kubectl auth whoami`) and stops
unless the answer is the role in the trust file.

| Message | What to do |
|---|---|
| `the AWS sign-in for profile ... is missing or has lapsed` | Sign in again and rerun. The script asks before it changes anything in the cluster |
| `kubectl: aws: [ERROR]: The config profile (...) could not be found` | Check `aws_profile`, and that the profile is in `~/.aws/config`. A profile that is only in `~/.aws/credentials` is not seen |
| `the cluster sees this sign-in as another identity than the trusted role` | Check `role_arn`, and that the role's access entry sets no user name of its own |
| `api_server is not an EKS endpoint of the region in eks.region` | Copy the endpoint again, and check `region` |
| `eks.certificate_authority_data does not match api_ca_sha256` | Compute the sha256 of the decoded data, not of the base64 text |

Later errors are printed as `kubectl` and `helm` write them and can name the role and the account, so read them
before you paste them anywhere. `make diag` removes the account ID from the ARNs and ECR registry hosts in its report,
but not the role name.

## Your own kubectl

You need `kubectl` yourself to mark a disposable cluster and, later, to delete the volumes. Make a kubeconfig of
your own for it. It holds no token. Never give it to a drydock script. For a cluster you already have, name your
own role in `--role-arn`.

```sh
aws eks update-kubeconfig --kubeconfig ~/.config/drydock/eks-kubeconfig --name <cluster-name> --region <region> \
  --role-arn arn:aws:iam::<account-id>:role/<cluster-name>-operator --profile drydock
eksk() { .bin/kubectl --kubeconfig ~/.config/drydock/eks-kubeconfig "$@"; }
```

The rest of this page uses `eksk` for that command.

## A disposable cluster

`existing` is for a cluster you keep. `disposable` is for one you will throw away: it runs only the `mock`
profile, so no paid model and no stored key can reach it. The cluster must say that it is disposable. You mark
it yourself, and no script does it for you:

```sh
uid=$(eksk get namespace kube-system -o jsonpath='{.metadata.uid}')
eksk -n kube-system create configmap drydock-e2e-disposable \
  --from-literal=mode=disposable --from-literal=cluster_uid="$uid"
(umask 077 && .bin/jq --arg uid "$uid" '. + {cluster_uid: $uid}' ~/.config/drydock/cluster-trust.json \
  >~/.config/drydock/disposable-trust.json) &&
  rm ~/.config/drydock/cluster-trust.json
trust=~/.config/drydock/disposable-trust.json
sha=$(shasum -a 256 "$trust" | cut -d ' ' -f 1)
DRYDOCK_PLATFORM=disposable DRYDOCK_DISPOSABLE_TRUST_FILE="$trust" DRYDOCK_DISPOSABLE_TRUST_SHA256="$sha" \
  make cluster-check
```

The disposable trust file is the other one plus `cluster_uid`. A disposable run is refused while
`cluster-trust.json` names the same cluster, so the commands remove that file. A cluster with the mark is
refused as `existing`. In each command below, put these three settings in place of `DRYDOCK_PLATFORM=existing`.

## Set up the cluster and install drydock

```sh
DRYDOCK_PLATFORM=existing make eks-setup
DRYDOCK_PLATFORM=existing DRYDOCK_KAGENT_CONFIG="$PWD/install/kagent-config-eks.yaml" make install
DRYDOCK_PLATFORM=existing make gateway
```

- `eks-setup` applies [`install/eks/storageclass.yaml`](../install/eks/storageclass.yaml): an encrypted gp3
  StorageClass, marked as the default. It applies only the committed file, and it stops if another class is the
  default. If your cluster has a default class that you want to keep, skip this step.
- `install` installs kagent and Agent Substrate. The EKS config puts the sandbox worker pool on the worker node.
- `gateway` installs the Gateway API and agentgateway.

### Give the mock an image

`make profile` installs the `mock` profile: a fake model, so no key and no cost. Off kind it refuses an image
that is not pinned by digest, so you name one in a deployment file.

[Signed releases](../images/README.md#signed-releases) says where drydock's published images are and how to
check one. EKS nodes can pull one only if it has been published and its package is public. Otherwise, build the
image and push it to Amazon ECR in the cluster's own region. You need rights in ECR for this, which the
provisioner policy does not give:

```sh
registry=<account-id>.dkr.ecr.<region>.amazonaws.com
aws ecr create-repository --repository-name drydock/mock-llm --region <region> --profile <admin profile>
aws ecr get-login-password --region <region> --profile <admin profile> |
  docker login --username AWS --password-stdin "$registry"
make image
docker tag drydock/mock-llm:dev-arm64 "$registry/drydock/mock-llm:mock"
docker push "$registry/drydock/mock-llm:mock"
docker logout "$registry"
```

`docker push` prints the digest.

Write the deployment file outside every git repository, because an ECR address holds your account ID. For
example `~/.config/drydock/eks-values.yaml`, mode 600:

```yaml
mock:
  image: <registry>/drydock/mock-llm@sha256:<digest>
```

Then install the chart and check the cluster:

```sh
DRYDOCK_PLATFORM=existing DRYDOCK_VALUES="$HOME/.config/drydock/eks-values.yaml" make profile
DRYDOCK_PLATFORM=existing make cluster-check
```

With the module's cluster, expect these lines at the end. They come from the module's settings, not from a
real run:

```text
storage class: default drydock-gp3 (ebs.csi.aws.com)
network policy: on (aws-node, by its own setting; not proven)
worker nodes: 1 labelled ate.dev/sandboxClass, 1 Ready
```

To use a real model instead, see [Choose a profile](deployment.md#choose-a-profile). No live profile has been
tried on EKS.

## What does not work off kind

`make orchestration`, `make orchestrator` and `make task` work on kind only. So on EKS no drydock command sets
up the orchestration gateway or asks an agent anything. Setting the gateway up by hand, with the chart's values,
has not been tried.

If you try it, keep the gateway to yourself as the operator. It runs in namespace `kagent`, beside the kagent
controller. A right to port-forward in a namespace covers every pod in it, so it reaches the controller too. Do
not give that right to anyone else.

## Turn the worker node off and on

While you do not need sandboxes, you can remove the worker node. Set `worker_nodes = 0` in `eks.tfvars`, then
run `make eks-plan` and `make eks-up`. Set it to `1` and do the same to bring it back.

Nothing checks for a run in progress: a run on that node fails. You still pay for the control plane, the system
node, the NAT gateway and the volumes.

## Upgrade Kubernetes, the nodes and the add-ons

EKS moves a cluster up one minor version at a time. Set `kubernetes_version` in `eks.tfvars` to the next one, then
run `make eks-plan`. The plan must say that the cluster and both node groups are updated in place, not replaced. Then
run `make eks-up`: it upgrades the control plane first and then replaces the nodes, so a run in progress fails.

Until you want the next version, keep `kubernetes_version` set to the one the cluster has:

- **Do not leave it unset.** It then follows drydock's default, which a newer drydock can raise. A plan that you make
  for another reason, such as a new address, would then upgrade Kubernetes and replace the nodes too.
- **EKS can upgrade the cluster by itself.** The module chooses standard support, which ends 14 months after EKS
  releases a version. EKS then upgrades the control plane and leaves the nodes as they are. Your next plan would take
  the control plane back, from 1.38 to 1.37 for example. Do not apply that plan. Set `kubernetes_version` to the
  version the cluster has now, and plan again: that plan updates the two node groups and not the cluster.
- **Do not lower it to undo an upgrade.** EKS can go back one version within 7 days, but the nodes must go first, and
  the module changes the control plane first. Follow AWS's
  [Roll back a cluster](https://docs.aws.amazon.com/eks/latest/userguide/rollback-cluster.html), and then set
  `kubernetes_version` to the version the cluster has. Do this only while the older version has standard support. After
  that, and so after every upgrade that EKS made by itself, stay on the new version: the older one needs extended
  support, which costs more and which the module does not allow.

Two things stay as they were made until you update them. Do both as an administrator of the account, because the
provisioner policy cannot list the versions to choose from:

- **The node images.** A node group keeps its image version until it is updated, so its nodes miss the security fixes
  of newer images. Update both node groups as AWS describes in
  [Update a managed node group](https://docs.aws.amazon.com/eks/latest/userguide/update-managed-node-group.html), and
  leave the launch template version as it is.
- **The add-ons.** EKS does not update them, not even after a Kubernetes upgrade. Update all five as AWS describes in
  [Update an Amazon EKS add-on](https://docs.aws.amazon.com/eks/latest/userguide/updating-an-add-on.html). Leave out
  the options for configuration values and for a role: the module has set what each add-on needs, and
  `--configuration-values '{}'`, which AWS's example has, removes it.

The module pins no version of either. EKS picks one when it makes them, so two clusters made on different days can
differ.

## When the sign-in lapses

An AWS sign-in lasts a limited time. When it has lapsed, the scripts stop and say so. Sign in again (for IAM
Identity Center, `aws sso login --profile drydock`) and run the same command.

For `eks-up` and `eks-down`, make a new plan first: a saved plan is used once. What an interrupted apply already
made is in the state, and the new plan takes it from there.

## Remove everything

These steps remove a cluster that the module made. drydock has no command that removes it from a cluster you
keep. Do them in order.

### 1. Delete the volumes

drydock's install makes two volume claims, and each claim made an EBS volume. The module does not know about
them, so delete the claims while the cluster still runs. This erases drydock's sessions and sandbox snapshots.

```sh
eksk -n ate-system scale deployment rustfs --replicas=0
eksk -n kagent scale deployment kagent-postgresql --replicas=0
eksk -n ate-system delete persistentvolumeclaim rustfs-data
eksk -n kagent delete persistentvolumeclaim kagent-postgresql
eksk get persistentvolume
```

Wait until the last command no longer lists the two volumes.

### 2. Destroy the cluster

```sh
AWS_PROFILE=drydock make eks-plan-destroy
AWS_PROFILE=drydock make eks-down
```

As with `eks-up`, read the plan, and type its sha256 when asked.

These can stop it, and the provisioner policy does not cover them, so an administrator clears them:

- Removing the node role is refused for `iam:RemoveRoleFromInstanceProfile`: remove the instance profile.
- A network interface that the pod network left behind holds a subnet: delete the interface.
- GuardDuty runtime monitoring added its own endpoint and security group to the VPC: delete them.

Then make a new destroy plan and run `eks-down` again.

If you made an ECR repository, delete it too:

```sh
aws ecr delete-repository --repository-name drydock/mock-llm --force --region <region> --profile <admin profile>
```

### 3. Look for what is left

```sh
AWS_PROFILE=drydock make eks-scan
```

The scan asks every enabled region for what carries the cluster's name or tag, and asks IAM for the five roles.
It deletes nothing. It prints one line for each thing it finds:

```text
found <region> <kind> <identifier>
```

One resource can be on two lines. Many identifiers are ARNs, which hold your account ID, so read the lines before
you paste them anywhere. The exit status says what happened:

| Status | Meaning |
|---|---|
| 0 | Nothing is left, and every call was answered |
| 1 | Something is left, or a call failed. A failed call is never "nothing left": the scan says it is incomplete |
| 2 | It refused to run: no sign-in or a lapsed one, the wrong account, or a file, tool or argument that is not right |

`make` prints a status of 1 or 2 as `Error 1` or `Error 2` and ends with 2 itself. To test the status in a
script, run `AWS_PROFILE=drydock hack/eks-scan.sh`.

The scan refuses to run while `DRYDOCK_PLATFORM` is `existing` or `disposable`. That is why this page sets it in
front of each command and never exports it.

If it lists something, try `eks-plan-destroy` and `eks-down` again. Delete what is still there yourself, in the
AWS console or with the AWS CLI, and run the scan again. Something you have just deleted can still be listed for
a while.

The scan looks only for the cluster. It does not look for your ECR repository or the two IAM policies.

When it says that nothing is left, you can delete the trust files, `eks-kubeconfig` and `eks-values.yaml` from
`~/.config/drydock`. The two IAM policies, and the role you sign in with, stay. Remove them by hand if you want.

## Where the token goes

`kubectl`, `helm` and the `kagent` installer run `aws eks get-token` themselves and keep the token in memory.
drydock never reads, stores or passes on a token. The kubeconfig that tells them to do this is written to a
private temporary directory and removed when the script ends. [The threat model](threat-model.md) and
"No secrets" in [`AGENTS.md`](../AGENTS.md) say what these scripts trust.
