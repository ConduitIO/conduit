# Provision a dedicated, fixed-size EC2 instance for the v0.21 CDC parity
# benchmark (Conduit vs Kafka Connect/Debezium vs Redpanda Connect).
#
# The instance runs only the benchmark: Docker + the benchi harness + the
# infra containers (Postgres, Kafka, Redpanda). Nothing else. Fixed core count
# and on-demand (not spot) so the A/A noise floor is tight and reproducible.
#
# Usage: see ../run-aws.sh

terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
    tls = {
      source  = "hashicorp/tls"
      version = "~> 4.0"
    }
  }
}

provider "aws" {
  region = var.region
}

# Latest Ubuntu 24.04 LTS (official Canonical AMI, via SSM parameter so the
# lookup never breaks on a renamed AMI).
data "aws_ssm_parameter" "ubuntu_ami" {
  name = "/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id"
}

data "aws_ami" "ubuntu" {
  most_recent = true
  owners      = ["099720109477"] # Canonical
  filter {
    name   = "image-id"
    values = [data.aws_ssm_parameter.ubuntu_ami.value]
  }
}

# A throwaway keypair, generated fresh each apply, used only for the benchmark.
resource "tls_private_key" "bench" {
  algorithm = "RSA"
  rsa_bits  = 2048
}

resource "aws_key_pair" "bench" {
  key_name   = "conduit-bench-${var.benchmark_name}"
  public_key = tls_private_key.bench.public_key_openssh
}

resource "aws_security_group" "bench" {
  name        = "conduit-bench-${var.benchmark_name}"
  description = "SSH only; all benchmark services are local to the instance via Docker."

  ingress {
    from_port   = 22
    to_port     = 22
    protocol    = "tcp"
    cidr_blocks = [var.ssh_cidr]
    description = "SSH for the runner."
  }

  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }
}

# The instance type's sustained EBS limits. gp3 allows up to 1000 MB/s and
# 16000 IOPS, but the instance caps what the volume can deliver: c6i.2xlarge
# sustains 312.5 MB/s and 12000 IOPS (bursting to 1250 MB/s for 30 minutes a
# day), c6i.8xlarge sustains 1250 MB/s and 40000 IOPS (aws ec2
# describe-instance-types, 2026-12-02). The volume is sized to the sustained
# figure so the disk limit is the same at minute 1 and at hour 3.
data "aws_ec2_instance_type" "bench" {
  instance_type = var.instance_type
}

locals {
  disk_throughput_mbps = coalesce(var.disk_throughput_mbps, min(1000, floor(data.aws_ec2_instance_type.bench.ebs_performance_baseline_throughput)))
  disk_iops            = coalesce(var.disk_iops, min(16000, data.aws_ec2_instance_type.bench.ebs_performance_baseline_iops))
}

resource "aws_instance" "bench" {
  ami                    = data.aws_ami.ubuntu.id
  instance_type          = var.instance_type
  key_name               = aws_key_pair.bench.key_name
  vpc_security_group_ids = [aws_security_group.bench.id]

  # Fixed throughput + capacity; the benchmark depends on quiet, predictable IO.
  # Before 2026-12-02 this was 125 MB/s / 3000 IOPS (the gp3 floor), and every
  # file arm hit it: Conduit's file destination sat at 124-126 MB/s at 1 and at
  # 50 tables, so file and S3 results measured bytes per record against the
  # disk, not the engine. Runs from before that date are disk-capped.
  root_block_device {
    volume_type           = "gp3"
    volume_size           = var.disk_size_gb
    iops                  = local.disk_iops
    throughput            = local.disk_throughput_mbps
    delete_on_termination = true
  }

  lifecycle {
    precondition {
      condition     = local.disk_throughput_mbps <= data.aws_ec2_instance_type.bench.ebs_performance_baseline_throughput
      error_message = "disk_throughput_mbps is above the instance type's sustained EBS throughput; the run would hit a burst limit partway through."
    }
    precondition {
      condition     = local.disk_iops <= data.aws_ec2_instance_type.bench.ebs_performance_baseline_iops
      error_message = "disk_iops is above the instance type's sustained EBS IOPS."
    }
    precondition {
      # gp3 allows at most 0.25 MB/s of throughput per provisioned IOPS.
      condition     = local.disk_throughput_mbps * 4 <= local.disk_iops
      error_message = "gp3 needs at least 4 IOPS per MB/s of throughput; raise disk_iops or lower disk_throughput_mbps."
    }
  }

  user_data = templatefile("${path.module}/user-data.sh", {
    benchi_version = var.benchi_version
  })

  tags = {
    Name = "conduit-bench-${var.benchmark_name}"
  }

  # On-demand, not spot: a spot reclaim mid-run would invalidate a whole round.
}
