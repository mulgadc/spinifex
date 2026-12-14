# Example 2: Bastion Host with Private Subnet
#
# Deploys a VPC with both public and private subnets. A bastion host in the
# public subnet provides SSH access to an isolated instance in the private
# subnet. The private instance has no internet connectivity. SSH reaches it
# only through the bastion, and it reaches S3 through a gateway VPC endpoint
# on its route table, with no internet or NAT gateway.
#
# Architecture:
#
#   WAN ──SSH──▶ Bastion (public subnet)
#                    │
#                    ▼ SSH (private IP)
#                 App Server (private subnet, no internet)
#                    │
#                    ▼ HTTPS via S3 gateway endpoint
#                 S3-compatible storage (Predastore)
#
# Usage:
#   export AWS_PROFILE=spinifex
#   tofu init && tofu apply
#
# After apply:
#   # SSH to the bastion
#   ssh -i bastion-demo.pem ubuntu@<bastion_ip>
#
#   # From the bastion, SSH to the private instance
#   # (the key is pre-installed at ~/.ssh/bastion-demo.pem via cloud-init)
#   ssh -i ~/.ssh/bastion-demo.pem ubuntu@<private_ip>
#
#   # From the private instance, reach S3 through the endpoint
#   # (the command is in the s3_check_from_private output)

terraform {
  required_version = ">= 1.6.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "6.66.0"
    }
    tls = {
      source  = "hashicorp/tls"
      version = "4.4.1"
    }
    local = {
      source  = "hashicorp/local"
      version = "2.9.1"
    }
  }
}

# ---------------------------------------------------------------------------
# Variables
# ---------------------------------------------------------------------------

variable "region" {
  type    = string
  default = "ap-southeast-2"
}

variable "instance_type" {
  type    = string
  default = "t3.small"
}

variable "spinifex_endpoint" {
  type        = string
  default     = "https://127.0.0.1:9999"
  description = "Spinifex AWS gateway endpoint"
}

variable "s3_gate_port" {
  type        = number
  default     = 8443
  description = "Port that S3 serves on at the S3 prefix-list addresses. AWS uses 443; Spinifex uses the Predastore gate port. The workbook assumes that all nodes use the same port."
}

# ---------------------------------------------------------------------------
# Provider
# ---------------------------------------------------------------------------

provider "aws" {
  region = var.region

  endpoints {
    ec2 = var.spinifex_endpoint
    iam = var.spinifex_endpoint
    sts = var.spinifex_endpoint
  }

  skip_metadata_api_check = true
  skip_region_validation  = true
}

# ---------------------------------------------------------------------------
# Data sources
# ---------------------------------------------------------------------------

data "aws_availability_zones" "available" {
  state = "available"
}

data "aws_ami" "ubuntu" {
  most_recent = true
  owners      = ["000000000000"]

  filter {
    name   = "name"
    values = ["*ubuntu-26.04*", "*ubuntu-24.04*"]
  }

  filter {
    name   = "virtualization-type"
    values = ["hvm"]
  }

  filter {
    name   = "root-device-type"
    values = ["ebs"]
  }
}

# ---------------------------------------------------------------------------
# SSH Key Pair (shared by bastion and private instances)
# ---------------------------------------------------------------------------

resource "tls_private_key" "bastion" {
  algorithm = "ED25519"
}

resource "aws_key_pair" "bastion" {
  key_name   = "bastion-demo"
  public_key = tls_private_key.bastion.public_key_openssh
}

resource "local_file" "bastion_pem" {
  filename        = "${path.module}/bastion-demo.pem"
  content         = tls_private_key.bastion.private_key_openssh
  file_permission = "0600"
}

# ---------------------------------------------------------------------------
# VPC
# ---------------------------------------------------------------------------

resource "aws_vpc" "main" {
  cidr_block           = "10.20.0.0/16"
  enable_dns_hostnames = true
  enable_dns_support   = true

  tags = {
    Name = "bastion-demo-vpc"
  }
}

# ---------------------------------------------------------------------------
# Internet Gateway — only the public subnet routes through this
# ---------------------------------------------------------------------------

resource "aws_internet_gateway" "igw" {
  vpc_id = aws_vpc.main.id

  tags = {
    Name = "bastion-demo-igw"
  }
}

# ---------------------------------------------------------------------------
# Public Subnet — bastion host lives here
# ---------------------------------------------------------------------------

resource "aws_subnet" "public" {
  vpc_id                  = aws_vpc.main.id
  cidr_block              = "10.20.1.0/24"
  availability_zone       = data.aws_availability_zones.available.names[0]
  map_public_ip_on_launch = true

  tags = {
    Name = "bastion-demo-public"
  }
}

resource "aws_route_table" "public" {
  vpc_id = aws_vpc.main.id

  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.igw.id
  }

  tags = {
    Name = "bastion-demo-public-rt"
  }
}

resource "aws_route_table_association" "public" {
  subnet_id      = aws_subnet.public.id
  route_table_id = aws_route_table.public.id
}

# ---------------------------------------------------------------------------
# Private Subnet — isolated instances live here (no public IPs, no internet)
# ---------------------------------------------------------------------------

resource "aws_subnet" "private" {
  vpc_id                  = aws_vpc.main.id
  cidr_block              = "10.20.2.0/24"
  availability_zone       = data.aws_availability_zones.available.names[0]
  map_public_ip_on_launch = false

  tags = {
    Name = "bastion-demo-private"
  }
}

# Private route table — no default route, no internet access
resource "aws_route_table" "private" {
  vpc_id = aws_vpc.main.id

  tags = {
    Name = "bastion-demo-private-rt"
  }
}

resource "aws_route_table_association" "private" {
  subnet_id      = aws_subnet.private.id
  route_table_id = aws_route_table.private.id
}

# ---------------------------------------------------------------------------
# S3 Gateway Endpoint — the private subnet reaches S3 with no internet route
# ---------------------------------------------------------------------------

data "aws_vpc_endpoint_service" "s3" {
  service      = "s3"
  service_type = "Gateway"
}

# Adds a route from the S3 prefix list to the endpoint in the private route
# table. The private route table still has no default route.
resource "aws_vpc_endpoint" "s3" {
  vpc_id            = aws_vpc.main.id
  service_name      = data.aws_vpc_endpoint_service.s3.service_name
  vpc_endpoint_type = "Gateway"
  route_table_ids   = [aws_route_table.private.id]

  tags = {
    Name = "bastion-demo-s3-endpoint"
  }
}

# ---------------------------------------------------------------------------
# Security Groups
# ---------------------------------------------------------------------------

# Bastion: SSH from anywhere
resource "aws_security_group" "bastion" {
  name        = "bastion-demo-bastion-sg"
  description = "Bastion: SSH from WAN"
  vpc_id      = aws_vpc.main.id

  ingress {
    description = "SSH"
    from_port   = 22
    to_port     = 22
    protocol    = "tcp"
    cidr_blocks = ["0.0.0.0/0"]
  }

  egress {
    description = "All outbound"
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }

  tags = {
    Name = "bastion-demo-bastion-sg"
  }
}

# Private instances: SSH only from the bastion security group. Egress stays
# inside the VPC, plus S3 through the gateway endpoint's prefix list.
resource "aws_security_group" "private" {
  name        = "bastion-demo-private-sg"
  description = "Private: SSH from bastion only"
  vpc_id      = aws_vpc.main.id

  ingress {
    description     = "SSH from bastion"
    from_port       = 22
    to_port         = 22
    protocol        = "tcp"
    security_groups = [aws_security_group.bastion.id]
  }

  egress {
    description = "VPC internal only"
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["10.20.0.0/16"]
  }

  egress {
    description     = "S3 through the gateway endpoint"
    from_port       = var.s3_gate_port
    to_port         = var.s3_gate_port
    protocol        = "tcp"
    prefix_list_ids = [aws_vpc_endpoint.s3.prefix_list_id]
  }

  tags = {
    Name = "bastion-demo-private-sg"
  }
}

# ---------------------------------------------------------------------------
# Bastion Host (public subnet)
# ---------------------------------------------------------------------------

resource "aws_instance" "bastion" {
  ami           = data.aws_ami.ubuntu.id
  instance_type = var.instance_type

  subnet_id              = aws_subnet.public.id
  vpc_security_group_ids = [aws_security_group.bastion.id]
  key_name               = aws_key_pair.bastion.key_name

  associate_public_ip_address = true

  # Copy the SSH private key onto the bastion so you can hop to private instances
  user_data_base64 = base64encode(<<-USERDATA
    #!/bin/bash
    set -euo pipefail
    mkdir -p /home/ubuntu/.ssh
    cat > /home/ubuntu/.ssh/bastion-demo.pem <<'KEY'
    ${tls_private_key.bastion.private_key_openssh}
    KEY
    chmod 600 /home/ubuntu/.ssh/bastion-demo.pem
    chown -R ubuntu:ubuntu /home/ubuntu/.ssh
  USERDATA
  )

  tags = {
    Name = "bastion-demo-bastion"
  }
}

# ---------------------------------------------------------------------------
# Private Instance (private subnet — no public IP, no internet)
# ---------------------------------------------------------------------------

resource "aws_instance" "private" {
  ami           = data.aws_ami.ubuntu.id
  instance_type = var.instance_type

  subnet_id              = aws_subnet.private.id
  vpc_security_group_ids = [aws_security_group.private.id]
  key_name               = aws_key_pair.bastion.key_name

  tags = {
    Name = "bastion-demo-private-app"
  }
}

# ---------------------------------------------------------------------------
# Outputs
# ---------------------------------------------------------------------------

output "note" {
  value = "EC2 instances can take 30+ seconds to boot after apply. If SSH is unreachable, wait and retry."
}

output "bastion_public_ip" {
  value = aws_instance.bastion.public_ip
}

output "private_instance_ip" {
  value = aws_instance.private.private_ip
}

output "ssh_to_bastion" {
  description = "SSH to the bastion host"
  value       = "ssh -i bastion-demo.pem ubuntu@${aws_instance.bastion.public_ip}"
}

output "ssh_to_private_from_bastion" {
  description = "From the bastion, SSH to the private instance (key is pre-installed via cloud-init)"
  value       = "ssh -i ~/.ssh/bastion-demo.pem ubuntu@${aws_instance.private.private_ip}"
}

output "s3_endpoint_id" {
  value = aws_vpc_endpoint.s3.id
}

output "s3_gateway_addresses" {
  description = "Addresses in the S3 prefix list that the private instance reaches through the endpoint"
  value       = [for c in aws_vpc_endpoint.s3.cidr_blocks : split("/", c)[0]]
}

output "s3_gate_port" {
  value = var.s3_gate_port
}

output "s3_check_from_private" {
  description = "Run on the private instance: an unsigned request gets an S3 AccessDenied error through the endpoint"
  value       = "curl -sk https://${split("/", aws_vpc_endpoint.s3.cidr_blocks[0])[0]}:${var.s3_gate_port}/"
}
