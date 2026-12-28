# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# Identity of the AWS acceptance-test YBA: an IAM role on the YBA VM
# (use_iam_instance_profile). It has no access key, so neither the Terraform state
# nor the test env holds an AWS credential.
#
# The role provisions universe EC2 (instances, volumes, SGs, key pairs), manages
# NLBs for the load-balancer attach tests, reads and writes backups in the
# fixture's S3 bucket, and uses the encryption-at-rest KMS key.

# EC2 to provision universe nodes; S3 scoped to the backups bucket for the
# storage-config tests. EC2 actions are not resource-scopable in a way YBA's
# dynamic provisioning tolerates, so EC2 is account-wide here (this is a
# throwaway dev account); S3 is scoped to just the backups bucket.
data "aws_iam_policy_document" "yba" {
  statement {
    sid       = "EC2Provisioning"
    effect    = "Allow"
    actions   = ["ec2:*"]
    resources = ["*"]
  }

  # NLB attach tests (yba_universe_load_balancer_config): the in-test aws_lb
  # plus the target groups and listeners YBA creates on it during attach. The
  # LB and target-group names are dynamic (name_prefix / YBA-derived), so like
  # EC2 this doesn't resource-scope usefully.
  statement {
    sid       = "LoadBalancerAttach"
    effect    = "Allow"
    actions   = ["elasticloadbalancing:*"]
    resources = ["*"]
  }

  # Creating the account's first load balancer auto-creates the ELB
  # service-linked role (AWSServiceRoleForElasticLoadBalancing); AWS denies
  # that CreateLoadBalancer call without this grant. The role persists after
  # first creation, so this only fires once per account — kept so the fixture
  # reproduces in a fresh account.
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

  # Encryption at rest (kms.tf): YBA makes these calls on the key when it
  # creates or edits a yba_aws_ear_config.
  statement {
    sid    = "EARKey"
    effect = "Allow"
    actions = [
      "kms:DescribeKey",
      "kms:GenerateDataKeyWithoutPlaintext",
      "kms:Encrypt",
      "kms:Decrypt",
    ]
    resources = [aws_kms_key.ear.arn]
  }

  statement {
    sid    = "BackupsBucket"
    effect = "Allow"
    actions = [
      "s3:ListBucket",
      "s3:GetBucketLocation",
      "s3:GetObject",
      "s3:PutObject",
      "s3:DeleteObject",
    ]
    resources = [
      aws_s3_bucket.backups.arn,
      "${aws_s3_bucket.backups.arn}/*",
    ]
  }
}

resource "aws_iam_policy" "yba" {
  name   = "${var.prefix}-yba"
  policy = data.aws_iam_policy_document.yba.json
}

data "aws_iam_policy_document" "ec2_assume" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["ec2.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "yba" {
  name               = "${var.prefix}-yba"
  assume_role_policy = data.aws_iam_policy_document.ec2_assume.json
}

resource "aws_iam_role_policy_attachment" "yba" {
  role       = aws_iam_role.yba.name
  policy_arn = aws_iam_policy.yba.arn
}

resource "aws_iam_instance_profile" "yba" {
  name = "${var.prefix}-yba"
  role = aws_iam_role.yba.name
}
