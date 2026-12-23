# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# The acceptance-test env as KEY='value' lines, ready to source into a shell.
# Holds the base topology (TF_VAR_AWS_*), the S3 backup location, and the YBA
# endpoint (TF_VAR_AWS_YBA_HOST/TF_VAR_AWS_YBA_API_KEY). `make -C acctest env`
# sources every fixture's test_env into the single, gitignored `env` file; CI
# writes that file back from the ACCTEST_ENV secret and sources it the same way.
#
# The yba_aws_provider resource takes the security group / VPC / subnet by *ID*
# (see internal/provider/aws/resource_aws_provider.go), so the SG/VPC/subnet
# vars are IDs. The access key id/secret are what YBA uses to authenticate.
#
# The YBA endpoint is tunnel-local: the VM has no public address. with-yba-tunnel.sh
# opens the tunnel with the same access key and AWS_YBA_SSH_*.

locals {
  test_env = <<-EOT
    TF_VAR_AWS_ACCESS_KEY_ID='${aws_iam_access_key.yba.id}'
    TF_VAR_AWS_SECRET_ACCESS_KEY='${aws_iam_access_key.yba.secret}'
    TF_VAR_AWS_SG_ID='${aws_security_group.main.id}'
    TF_VAR_AWS_VPC_ID='${aws_vpc.main.id}'
    TF_VAR_AWS_ZONE_SUBNET_ID='${aws_subnet.ybdb[0].id}'
    TF_VAR_AWS_ZONE_SUBNET_ID_2='${aws_subnet.ybdb[1].id}'
    TF_VAR_AWS_AMI_ID='${data.aws_ami.almalinux.id}'
    TF_VAR_AWS_AMI_ID_NEW='${data.aws_ami.almalinux.id}'
    TF_VAR_AWS_AMI_ID_OLD='${data.aws_ami.almalinux_prev.id}'
    TF_VAR_S3_BACKUP_LOCATION='s3://${aws_s3_bucket.backups.bucket}'
    TF_VAR_AWS_EAR_KEY_ARN='${aws_kms_key.ear.arn}'
    TF_VAR_AWS_YBA_HOST='${local.yba_api_host}'
    TF_VAR_AWS_YBA_API_KEY='${yba_customer_resource.customer.api_token}'
    AWS_YBA_SSH_USER='${var.yba_admin_user}'
    AWS_YBA_SSH_PRIVATE_KEY_B64='${base64encode(tls_private_key.yba.private_key_openssh)}'
    AWS_ACCESS_KEY_ID='${aws_iam_access_key.yba.id}'
    AWS_SECRET_ACCESS_KEY='${aws_iam_access_key.yba.secret}'
  EOT
}

# The acceptance-test env, read at run time by `make -C acctest env`.
output "test_env" {
  description = "Acceptance-test env (TF_VAR_AWS_*) as KEY='value' lines."
  value       = local.test_env
  sensitive   = true # contains the AWS secret key, the YBA API key and the YBA VM SSH key
}

output "yba_url" {
  description = "YBA UI/API endpoint; reachable only while a tunnel is up (acctest/with-yba-tunnel.sh)."
  value       = "https://${local.yba_api_host}"
}

output "yba_username" {
  description = "Username (email) of the initial YBA superuser."
  value       = var.yba_username
}

output "yba_password" {
  description = "Password of the initial YBA superuser."
  value       = random_password.customer.result
  sensitive   = true
}

# with-yba-tunnel.sh -s aws reads it to open the tunnel during an apply or a
# destroy, before there is an acctest/env.
output "yba_ssh_private_key_b64" {
  description = "Private SSH key of the YBA VM, base64-encoded."
  value       = base64encode(tls_private_key.yba.private_key_openssh)
  sensitive   = true
}
