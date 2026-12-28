# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# How the acceptance-test workflows sign in to AWS, with no key. GitHub signs a
# token for the job, and AWS exchanges it for a session of the role below. The
# role opens the tunnel to the YBA VM and creates the load balancers of
# TestAccLong_UniverseLoadBalancerConfig_AWS. YBA uses its own role (iam.tf).
#
# The role trusts the jobs that run in the repository's `acctest` environment,
# which both workflows name. Fork pull requests never run, see
# .github/workflows/acctest.yml.

locals {
  github_oidc_url = "https://token.actions.githubusercontent.com"
  github_oidc_arn = var.create_github_oidc_provider ? aws_iam_openid_connect_provider.github[0].arn : data.aws_iam_openid_connect_provider.github[0].arn
}

# An AWS account holds one provider per URL. Set create_github_oidc_provider to
# false when the account already has it.
resource "aws_iam_openid_connect_provider" "github" {
  count = var.create_github_oidc_provider ? 1 : 0

  url            = local.github_oidc_url
  client_id_list = ["sts.amazonaws.com"]
}

data "aws_iam_openid_connect_provider" "github" {
  count = var.create_github_oidc_provider ? 0 : 1

  url = local.github_oidc_url
}

data "aws_iam_policy_document" "github_assume" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRoleWithWebIdentity"]

    principals {
      type        = "Federated"
      identifiers = [local.github_oidc_arn]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:aud"
      values   = ["sts.amazonaws.com"]
    }

    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:sub"
      values   = ["repo:yugabyte/terraform-provider-yba:environment:acctest"]
    }
  }
}

resource "aws_iam_role" "github" {
  name                 = "${var.prefix}-github"
  description          = "Acceptance-test jobs of yugabyte/terraform-provider-yba"
  assume_role_policy   = data.aws_iam_policy_document.github_assume.json
  max_session_duration = 7200 # the workflows' timeout-minutes
}

data "aws_iam_policy_document" "github" {
  # with-yba-tunnel.sh finds the VM and its endpoint, and the AWS provider reads
  # the subnets of a load balancer.
  statement {
    sid       = "Describe"
    effect    = "Allow"
    actions   = ["ec2:Describe*"]
    resources = ["*"]
  }

  # SSH only, through the fixture's endpoint only.
  statement {
    sid       = "YBATunnel"
    effect    = "Allow"
    actions   = ["ec2-instance-connect:OpenTunnel"]
    resources = [aws_ec2_instance_connect_endpoint.main.arn]

    condition {
      test     = "NumericEquals"
      variable = "ec2-instance-connect:remotePort"
      values   = ["22"]
    }
  }

  # The names are generated (name_prefix), so this does not scope usefully.
  statement {
    sid       = "LoadBalancers"
    effect    = "Allow"
    actions   = ["elasticloadbalancing:*"]
    resources = ["*"]
  }

  # The account's first load balancer creates this role.
  statement {
    sid     = "ELBServiceLinkedRole"
    effect  = "Allow"
    actions = ["iam:CreateServiceLinkedRole"]
    resources = [
      "arn:aws:iam::*:role/aws-service-role/elasticloadbalancing.amazonaws.com/*",
    ]

    condition {
      test     = "StringEquals"
      variable = "iam:AWSServiceName"
      values   = ["elasticloadbalancing.amazonaws.com"]
    }
  }
}

resource "aws_iam_role_policy" "github" {
  name   = "${var.prefix}-github"
  role   = aws_iam_role.github.id
  policy = data.aws_iam_policy_document.github.json
}
