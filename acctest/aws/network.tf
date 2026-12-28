# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# One VPC with four private subnets (one for the YBA control-plane VM, three for
# the YBDB universe nodes YBA provisions, one per us-west-2 zone) and a small
# public one that holds only the NAT gateway. No VM has a public address: egress
# goes through the NAT gateway, ingress through the EC2 Instance Connect Endpoint
# (acctest/with-yba-tunnel.sh). One VPC means no peering needed.

# us-west-2a/b/c, in order. The YBA VM lands in the first; the three YBDB
# subnets map one-to-one onto these zones.
locals {
  azs = [for s in ["a", "b", "c"] : "${var.aws_region}${s}"]
}

resource "aws_vpc" "main" {
  cidr_block           = var.vpc_cidr
  enable_dns_support   = true
  enable_dns_hostnames = true

  tags = { Name = "${var.prefix}-vpc" }
}

resource "aws_internet_gateway" "main" {
  vpc_id = aws_vpc.main.id

  tags = { Name = "${var.prefix}-igw" }
}

# Subnet hosting the YBA control-plane VM.
resource "aws_subnet" "yba" {
  vpc_id            = aws_vpc.main.id
  cidr_block        = var.yba_subnet_cidr
  availability_zone = local.azs[0]

  tags = { Name = "${var.prefix}-yba" }
}

# Three subnets hosting YBDB universe nodes, one per us-west-2 zone. The AWS
# multi-zone acceptance test references the first two (AWS_ZONE_SUBNET_ID and
# AWS_ZONE_SUBNET_ID_2); the single-zone tests use the first (AWS_ZONE_SUBNET_ID).
resource "aws_subnet" "ybdb" {
  count             = length(var.ybdb_subnet_cidrs)
  vpc_id            = aws_vpc.main.id
  cidr_block        = var.ybdb_subnet_cidrs[count.index]
  availability_zone = local.azs[count.index]

  tags = { Name = "${var.prefix}-ybdb-${count.index + 1}" }
}

# Public subnet for the NAT gateway. No VM runs here.
resource "aws_subnet" "nat" {
  vpc_id            = aws_vpc.main.id
  cidr_block        = var.nat_subnet_cidr
  availability_zone = local.azs[0]

  tags = { Name = "${var.prefix}-nat" }
}

resource "aws_route_table" "public" {
  vpc_id = aws_vpc.main.id

  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.main.id
  }

  tags = { Name = "${var.prefix}-public" }
}

resource "aws_route_table_association" "nat" {
  subnet_id      = aws_subnet.nat.id
  route_table_id = aws_route_table.public.id
}

# Egress for VMs with no public address: the YBA install downloads its
# packages, and universe nodes reach package mirrors and YBA's release store.
resource "aws_eip" "nat" {
  domain = "vpc"

  tags = { Name = "${var.prefix}-nat" }
}

resource "aws_nat_gateway" "main" {
  allocation_id = aws_eip.nat.id
  subnet_id     = aws_subnet.nat.id

  tags = { Name = "${var.prefix}-nat" }

  depends_on = [aws_internet_gateway.main]
}

resource "aws_route_table" "private" {
  vpc_id = aws_vpc.main.id

  route {
    cidr_block     = "0.0.0.0/0"
    nat_gateway_id = aws_nat_gateway.main.id
  }

  tags = { Name = "${var.prefix}-private" }
}

resource "aws_route_table_association" "yba" {
  subnet_id      = aws_subnet.yba.id
  route_table_id = aws_route_table.private.id
}

resource "aws_route_table_association" "ybdb" {
  count          = length(aws_subnet.ybdb)
  subnet_id      = aws_subnet.ybdb[count.index].id
  route_table_id = aws_route_table.private.id
}

# The only way in from outside the VPC. AWS checks the caller's IAM permission
# (ec2-instance-connect:OpenTunnel) before it forwards anything, and it forwards
# SSH only, so the YBA API rides inside the SSH connection.
resource "aws_ec2_instance_connect_endpoint" "main" {
  subnet_id          = aws_subnet.yba.id
  security_group_ids = [aws_security_group.main.id]
  preserve_client_ip = false

  tags = { Name = "${var.prefix}-yba" }
}

# Security group, kept minimal: allow everything inside the VPC (and within the
# group itself, for the YBDB nodes YBA places here), and nothing from outside it.
# Exposed as TF_VAR_AWS_SG_ID for the yba_aws_provider tests.
#
# Rules are declared inline (not as standalone aws_security_group_rule resources)
# so Terraform owns the full rule set and reconciles it declaratively; mixing the
# two models lets externally-present rules collide with standalone ones
# (InvalidPermission.Duplicate).
resource "aws_security_group" "main" {
  name        = "${var.prefix}-sg"
  description = "YBA acceptance-test: intra-VPC only"
  vpc_id      = aws_vpc.main.id

  # All traffic between members of this group (the YBDB nodes YBA places here).
  ingress {
    description = "Intra-SG (self) all traffic"
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    self        = true
  }

  # All traffic from inside the VPC (YBA <-> YBDB, YBDB <-> YBDB).
  ingress {
    description = "Intra-VPC all traffic"
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = [var.vpc_cidr]
  }

  egress {
    description = "Allow all egress"
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }

  tags = { Name = "${var.prefix}-sg" }
}
