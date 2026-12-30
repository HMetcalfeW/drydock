# The network: two private subnets, one public one, one NAT gateway and no rule that lets the internet in.
# Run with -var-file=eks.tfvars.example. The provider is mocked, so an apply creates nothing: it gives
# every ID a value, which lets a run check what is wired to what.
mock_provider "aws" {
  # The mock invents computed values, and the provider validates ARNs, so give the ARN a valid shape.
  mock_resource "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::111122223333:role/mock"
    }
  }
}

run "the_subnets" {
  assert {
    condition     = aws_vpc.main.cidr_block == "10.64.0.0/16" && aws_vpc.main.enable_dns_support && aws_vpc.main.enable_dns_hostnames
    error_message = "the VPC has the default range and the DNS settings a private API endpoint needs"
  }

  assert {
    condition     = length(aws_subnet.private) == 2 && join(",", [for s in aws_subnet.private : s.availability_zone]) == join(",", var.availability_zones)
    error_message = "there are two private subnets, one in each zone"
  }

  assert {
    condition     = join(",", [for s in aws_subnet.private : s.cidr_block]) == "10.64.0.0/20,10.64.16.0/20" && aws_subnet.public.cidr_block == "10.64.32.0/20"
    error_message = "the three subnets have separate ranges inside the VPC"
  }

  assert {
    condition     = aws_subnet.public.availability_zone == var.availability_zones[0]
    error_message = "the public subnet is in the first zone, with the nodes"
  }

  assert {
    condition     = alltrue([for s in concat(aws_subnet.private, [aws_subnet.public]) : s.vpc_id == aws_vpc.main.id && s.map_public_ip_on_launch != true])
    error_message = "every subnet is in the VPC and none gives an instance a public address"
  }
}

run "the_subnets_follow_the_vpc_range" {
  variables {
    vpc_cidr = "10.10.0.0/16"
  }

  assert {
    condition     = join(",", [for s in aws_subnet.private : s.cidr_block]) == "10.10.0.0/20,10.10.16.0/20" && aws_subnet.public.cidr_block == "10.10.32.0/20"
    error_message = "the subnets are cut from vpc_cidr"
  }
}

run "one_nat_gateway_and_one_elastic_ip" {
  assert {
    condition     = aws_nat_gateway.main.allocation_id == aws_eip.nat.id && aws_eip.nat.domain == "vpc"
    error_message = "the NAT gateway holds the one Elastic IP"
  }

  assert {
    condition     = aws_nat_gateway.main.subnet_id == aws_subnet.public.id
    error_message = "the NAT gateway is in the public subnet"
  }
}

run "the_routes" {
  assert {
    condition     = aws_internet_gateway.main.vpc_id == aws_vpc.main.id && aws_route_table.public.vpc_id == aws_vpc.main.id && aws_route_table.private.vpc_id == aws_vpc.main.id
    error_message = "the gateway and both route tables belong to the VPC"
  }

  assert {
    condition     = aws_route.public.route_table_id == aws_route_table.public.id && aws_route.public.destination_cidr_block == "0.0.0.0/0" && aws_route.public.gateway_id == aws_internet_gateway.main.id
    error_message = "the public route table leaves through the internet gateway"
  }

  assert {
    condition     = aws_route.private.route_table_id == aws_route_table.private.id && aws_route.private.destination_cidr_block == "0.0.0.0/0" && aws_route.private.nat_gateway_id == aws_nat_gateway.main.id
    error_message = "the private route table leaves through the NAT gateway"
  }

  assert {
    condition     = aws_route.private.gateway_id == null && length(aws_route_table.private.route) == 0
    error_message = "the private route table has no route to the internet gateway"
  }

  assert {
    condition     = aws_route_table_association.public.subnet_id == aws_subnet.public.id && aws_route_table_association.public.route_table_id == aws_route_table.public.id
    error_message = "the public subnet uses the public route table"
  }

  assert {
    condition     = length(aws_route_table_association.private) == 2 && alltrue([for i, a in aws_route_table_association.private : a.subnet_id == aws_subnet.private[i].id && a.route_table_id == aws_route_table.private.id])
    error_message = "both private subnets use the private route table"
  }
}

run "the_s3_endpoint" {
  assert {
    condition     = aws_vpc_endpoint.s3.vpc_endpoint_type == "Gateway" && aws_vpc_endpoint.s3.service_name == "com.amazonaws.${var.region}.s3"
    error_message = "the endpoint is a gateway endpoint for S3"
  }

  assert {
    condition     = aws_vpc_endpoint.s3.vpc_id == aws_vpc.main.id && aws_vpc_endpoint.s3.route_table_ids == toset([aws_route_table.private.id])
    error_message = "the endpoint is on the private route table"
  }
}

run "the_default_security_group" {
  assert {
    condition     = aws_default_security_group.main.vpc_id == aws_vpc.main.id && length(aws_default_security_group.main.ingress) == 0 && length(aws_default_security_group.main.egress) == 0
    error_message = "the VPC's default security group has no rule"
  }
}
