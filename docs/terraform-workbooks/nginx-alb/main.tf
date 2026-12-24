# Example: Nginx Web Servers with ALB on Spinifex
#
# Deploys a VPC with two public subnets hosting Nginx EC2 instances and an
# internet-facing Application Load Balancer. Workers sit in public subnets
# with auto-assigned public IPs purely so cloud-init can apt-install nginx.
# The ALB targets them by primary private IP (target_type=instance), so
# load-balanced traffic stays on the private VPC network.
#
# In a production deployment, workers would be in private subnets with
# nginx baked into a custom AMI (or installed via a private repository
# mirror), and a NAT Gateway would be unnecessary for this workload.
#
# Each server also runs a small Python service behind Nginx at /api/status. It
# reads an API key from SSM Parameter Store with the instance's IAM role, calls
# a mock API with that key, and returns the result.
#
# Demonstrates: VPC, public subnets, internet gateway, route tables,
# security group, key pair, cloud-init user-data, EC2 instances with
# auto-assigned public IPs, an optional placement group, ALB, target group,
# listener, SSM parameters (String, StringList and SecureString), and an
# instance role that can read only those parameters.
#
# server_count sets how many web servers launch (default 2). Setting
# placement_strategy = "spread" puts each one on a different Spinifex node,
# so a three-node cluster with server_count = 3 can lose any node and keep
# serving through the ALB.
#
# Usage:
#   cd spinifex/docs/terraform-workbooks/nginx-alb
#   export AWS_PROFILE=spinifex
#   tofu init && tofu apply
#
# After apply, fetch the ALB's public IP (the *.elb.spx3.net DNS name
# resolves only on the cluster nodes):
#
#   aws elbv2 describe-load-balancers --names nginx-alb \
#     --query 'LoadBalancers[0].AvailabilityZones[].LoadBalancerAddresses[].IpAddress' \
#     --output text
#
# Then:
#   curl http://<alb_public_ip>               # Load-balanced Nginx (alternates between instances)
#   curl http://<alb_public_ip>/api/status    # Mock API call with the key from Parameter Store
#
# Replace the API key without touching the servers:
#   tofu apply -replace=random_password.api_key
#
# Three servers, one per node:
#   tofu apply -var server_count=3 -var placement_strategy=spread

terraform {
  required_version = ">= 1.6.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "5.65.0"
    }
    tls = {
      source  = "hashicorp/tls"
      version = "4.4.1"
    }
    local = {
      source  = "hashicorp/local"
      version = "2.9.1"
    }
    random = {
      source  = "hashicorp/random"
      version = "3.9.1"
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

variable "server_count" {
  type        = number
  default     = 2
  description = "Number of Nginx web servers behind the ALB"

  validation {
    condition     = var.server_count >= 1
    error_message = "server_count must be at least 1."
  }
}

variable "placement_strategy" {
  type        = string
  default     = ""
  description = "Placement group strategy for the web servers: spread (one per node), cluster (all on one node), or empty for none"

  validation {
    condition     = contains(["", "spread", "cluster"], var.placement_strategy)
    error_message = "placement_strategy must be spread, cluster, or empty."
  }
}

variable "spinifex_endpoint" {
  type        = string
  default     = "https://127.0.0.1:9999"
  description = "Spinifex AWS gateway endpoint"
}

variable "ssm_endpoint" {
  type        = string
  default     = ""
  description = "SSM endpoint the web servers call. Empty uses the cluster's own name, https://ssm.<region>.services.internal:9999"
}

variable "ca_cert_file" {
  type        = string
  default     = ""
  description = "Spinifex CA certificate the web servers trust. Empty uses the copy installed on a Spinifex node"
}

locals {
  parameter_path = "/nginx-alb"
  ssm_endpoint   = var.ssm_endpoint != "" ? var.ssm_endpoint : "https://ssm.${var.region}.services.internal:9999"

  # Where Spinifex installs its CA on Debian and Ubuntu, then on Oracle Linux.
  node_ca_files = [
    "/usr/local/share/ca-certificates/spinifex-ca.crt",
    "/etc/pki/ca-trust/source/anchors/spinifex-ca.crt",
  ]
  ca_cert_file = var.ca_cert_file != "" ? var.ca_cert_file : [for f in local.node_ca_files : f if fileexists(f)][0]
}

# ---------------------------------------------------------------------------
# Provider — point the AWS provider at Spinifex
# ---------------------------------------------------------------------------

provider "aws" {
  region = var.region

  endpoints {
    ec2                    = var.spinifex_endpoint
    iam                    = var.spinifex_endpoint
    sts                    = var.spinifex_endpoint
    elasticloadbalancingv2 = var.spinifex_endpoint
    ssm                    = var.spinifex_endpoint
  }

  skip_metadata_api_check = true
  skip_region_validation  = true
}

# ---------------------------------------------------------------------------
# Data sources
# ---------------------------------------------------------------------------

data "aws_caller_identity" "current" {}

data "aws_availability_zones" "available" {
  state = "available"
}

data "aws_ami" "ubuntu" {
  most_recent = true
  owners      = ["000000000000"] # Spinifex system images

  filter {
    name   = "name"
    values = ["*ubuntu-26.04*", "*ubuntu-24.04*"]
  }
}

# ---------------------------------------------------------------------------
# SSH Key Pair
# ---------------------------------------------------------------------------

resource "tls_private_key" "nginx" {
  algorithm = "ED25519"
}

resource "aws_key_pair" "nginx" {
  key_name   = "nginx-alb-demo"
  public_key = tls_private_key.nginx.public_key_openssh
}

resource "local_file" "nginx_pem" {
  filename        = "${path.module}/nginx-alb-demo.pem"
  content         = tls_private_key.nginx.private_key_openssh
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
    Name = "nginx-alb-vpc"
  }
}

# ---------------------------------------------------------------------------
# Internet Gateway
# ---------------------------------------------------------------------------

resource "aws_internet_gateway" "igw" {
  vpc_id = aws_vpc.main.id

  tags = {
    Name = "nginx-alb-igw"
  }
}

# ---------------------------------------------------------------------------
# Public Subnets (two AZs for the ALB and NAT Gateway)
# ---------------------------------------------------------------------------

resource "aws_subnet" "public_a" {
  vpc_id                  = aws_vpc.main.id
  cidr_block              = "10.20.1.0/24"
  availability_zone       = data.aws_availability_zones.available.names[0]
  map_public_ip_on_launch = true

  tags = {
    Name = "nginx-alb-public-a"
  }
}

resource "aws_subnet" "public_b" {
  vpc_id                  = aws_vpc.main.id
  cidr_block              = "10.20.2.0/24"
  availability_zone       = data.aws_availability_zones.available.names[0]
  map_public_ip_on_launch = true

  tags = {
    Name = "nginx-alb-public-b"
  }
}

# ---------------------------------------------------------------------------
# Route Table — public subnets egress via IGW
# ---------------------------------------------------------------------------

resource "aws_route_table" "public" {
  vpc_id = aws_vpc.main.id

  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.igw.id
  }

  tags = {
    Name = "nginx-alb-public-rt"
  }
}

resource "aws_route_table_association" "public_a" {
  subnet_id      = aws_subnet.public_a.id
  route_table_id = aws_route_table.public.id
}

resource "aws_route_table_association" "public_b" {
  subnet_id      = aws_subnet.public_b.id
  route_table_id = aws_route_table.public.id
}

# ---------------------------------------------------------------------------
# Security Group — SSH + HTTP inbound, all outbound
# ---------------------------------------------------------------------------

resource "aws_security_group" "web" {
  name        = "nginx-alb-sg"
  description = "Allow SSH and HTTP inbound"
  vpc_id      = aws_vpc.main.id

  ingress {
    description = "SSH"
    from_port   = 22
    to_port     = 22
    protocol    = "tcp"
    cidr_blocks = ["0.0.0.0/0"]
  }

  ingress {
    description = "HTTP"
    from_port   = 80
    to_port     = 80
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
    Name = "nginx-alb-sg"
  }
}

# ---------------------------------------------------------------------------
# Placement Group — optional; spread puts each web server on its own node
# ---------------------------------------------------------------------------

resource "aws_placement_group" "web" {
  count    = var.placement_strategy == "" ? 0 : 1
  name     = "nginx-alb-${var.placement_strategy}"
  strategy = var.placement_strategy
}

# ---------------------------------------------------------------------------
# SSM Parameter Store — the API key and the settings the web servers read.
# The key is also in the Terraform state, so protect the state file.
# ---------------------------------------------------------------------------

resource "random_password" "api_key" {
  length  = 40
  special = false
}

resource "aws_ssm_parameter" "api_key" {
  name        = "${local.parameter_path}/api-key"
  description = "Key the web servers send to the API"
  type        = "SecureString"
  value       = random_password.api_key.result

  tags = {
    Name = "nginx-alb-api-key"
  }
}

# The mock API checks each key against this digest, so it never stores the key.
resource "aws_ssm_parameter" "api_key_sha256" {
  name        = "${local.parameter_path}/api-key-sha256"
  description = "SHA-256 digest of the key the API accepts"
  type        = "String"
  value       = sha256(random_password.api_key.result)

  tags = {
    Name = "nginx-alb-api-key-sha256"
  }
}

resource "aws_ssm_parameter" "api_scopes" {
  name        = "${local.parameter_path}/api-scopes"
  description = "Scopes the web servers ask the API for"
  type        = "StringList"
  value       = "status:read,content:read"

  tags = {
    Name = "nginx-alb-api-scopes"
  }
}

# ---------------------------------------------------------------------------
# IAM Instance Role — may read the parameters above and nothing else
# ---------------------------------------------------------------------------

resource "aws_iam_role" "web" {
  name = "nginx-alb-role"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "ec2.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "web_parameters" {
  name = "read-parameters"
  role = aws_iam_role.web.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid    = "ReadParameters"
      Effect = "Allow"
      Action = ["ssm:GetParametersByPath"]
      Resource = [
        "arn:aws:ssm:${var.region}:${data.aws_caller_identity.current.account_id}:parameter${local.parameter_path}",
        "arn:aws:ssm:${var.region}:${data.aws_caller_identity.current.account_id}:parameter${local.parameter_path}/*",
      ]
    }]
  })
}

resource "aws_iam_instance_profile" "web" {
  name = "nginx-alb-profile"
  role = aws_iam_role.web.name
}

# ---------------------------------------------------------------------------
# EC2 Instances — Nginx servers with distinct landing pages, alternating
# between the two public subnets
# ---------------------------------------------------------------------------

resource "aws_instance" "nginx" {
  count = var.server_count

  ami             = data.aws_ami.ubuntu.id
  instance_type   = var.instance_type
  placement_group = one(aws_placement_group.web[*].name)

  subnet_id              = count.index % 2 == 0 ? aws_subnet.public_a.id : aws_subnet.public_b.id
  vpc_security_group_ids = [aws_security_group.web.id]
  key_name               = aws_key_pair.nginx.key_name
  iam_instance_profile   = aws_iam_instance_profile.web.name

  # The role must be able to read the parameters before the service starts.
  depends_on = [aws_iam_role_policy.web_parameters]

  user_data_base64 = base64encode(<<-USERDATA
    #!/bin/bash
    set -euo pipefail

    apt-get update -y
    apt-get install -y nginx python3-boto3

    INSTANCE_ID=$(cat /var/lib/cloud/data/instance-id 2>/dev/null || hostname)
    cat > /var/www/html/index.html <<HTML
    <!DOCTYPE html>
    <html>
    <head><title>Spinifex Demo (ALB)</title></head>
    <body style="font-family: sans-serif; max-width: 600px; margin: 80px auto;">
      <h1>Hello from Spinifex!</h1>
      <p><strong>Instance:</strong> $INSTANCE_ID (Server ${count.index + 1})</p>
      <p>This Nginx server is behind an Application Load Balancer.</p>
      <p>API status: <code id="api">loading</code></p>
      <script>
        fetch("/api/status").then(r => r.text()).then(t => {
          document.getElementById("api").textContent = t;
        });
      </script>
      <hr>
      <p><small>Provisioned via cloud-init user-data.</small></p>
    </body>
    </html>
    HTML

    mkdir -p /opt/api-status
    echo ${filebase64(local.ca_cert_file)} | base64 -d > /opt/api-status/spinifex-ca.pem

    # The AWS SDK reads its endpoint, region and CA from here, so the code
    # below is the same as it is on AWS.
    cat > /opt/api-status/env <<'ENVFILE'
    AWS_ENDPOINT_URL_SSM=${local.ssm_endpoint}
    AWS_DEFAULT_REGION=${var.region}
    AWS_CA_BUNDLE=/opt/api-status/spinifex-ca.pem
    PARAMETER_PATH=${local.parameter_path}
    SERVER_NAME=nginx-alb-${count.index + 1}
    ENVFILE

    cat > /opt/api-status/app.py <<'PYEOF'
    """Reads an API key from Parameter Store and calls a mock API with it."""

    import hashlib
    import hmac
    import http.client
    import json
    import os
    import threading
    import time
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

    import boto3
    from botocore.exceptions import BotoCoreError, ClientError

    CACHE_SECONDS = 15
    ssm = boto3.client("ssm")
    lock = threading.Lock()
    cache = {"expires": 0, "parameters": {}}


    def key_matches(key, found):
        """Reports whether key is the one the API's digest describes."""
        digest = hashlib.sha256(key.encode()).hexdigest()
        return hmac.compare_digest(digest, found["api-key-sha256"]["Value"])


    def parameters():
        """Returns the parameters under the path, keyed by their last name."""
        with lock:
            if time.monotonic() >= cache["expires"]:
                pages = ssm.get_paginator("get_parameters_by_path").paginate(
                    Path=os.environ["PARAMETER_PATH"], WithDecryption=True
                )
                found = {p["Name"].rsplit("/", 1)[1]: p for page in pages for p in page["Parameters"]}
                # A key replaced a moment before its digest does not match it
                # yet, so keep the last pair that did.
                if not cache["parameters"] or key_matches(found["api-key"]["Value"], found):
                    cache["parameters"] = found
                cache["expires"] = time.monotonic() + CACHE_SECONDS
            return cache["parameters"]


    class Handler(BaseHTTPRequestHandler):
        def reply(self, status, body):
            data = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)


    class MockAPI(Handler):
        """Stands in for a third-party API that needs a key."""

        def do_GET(self):
            sent = self.headers.get("Authorization", "").removeprefix("Bearer ")
            if not key_matches(sent, parameters()):
                self.reply(401, {"message": "invalid API key"})
                return
            self.reply(200, {"message": "Hello from the mock API"})


    class Status(Handler):
        def do_GET(self):
            if self.path != "/api/status":
                self.reply(404, {"error": "not found"})
                return
            try:
                found = parameters()
                key = found["api-key"]
                api = http.client.HTTPConnection("127.0.0.1", 8081, timeout=5)
                api.request("GET", "/", headers={"Authorization": "Bearer " + key["Value"]})
                response = api.getresponse()
                content = json.loads(response.read())
                scopes = found["api-scopes"]["Value"].split(",")
            except ClientError as err:
                self.reply(502, {"error": err.response["Error"]["Code"]})
                return
            except (BotoCoreError, KeyError, OSError, ValueError, http.client.HTTPException) as err:
                self.reply(502, {"error": type(err).__name__})
                return
            self.reply(200 if response.status == 200 else 502, {
                "server": os.environ["SERVER_NAME"],
                "api_status": response.status,
                "api_content": content["message"],
                "api_key_type": key["Type"],
                "api_key_version": key["Version"],
                "api_scopes": scopes,
            })


    mock = ThreadingHTTPServer(("127.0.0.1", 8081), MockAPI)
    threading.Thread(target=mock.serve_forever, daemon=True).start()
    ThreadingHTTPServer(("127.0.0.1", 8080), Status).serve_forever()
    PYEOF

    cat > /etc/systemd/system/api-status.service <<'UNIT'
    [Unit]
    Description=API status example
    Wants=network-online.target
    After=network-online.target

    [Service]
    EnvironmentFile=/opt/api-status/env
    ExecStart=/usr/bin/python3 /opt/api-status/app.py
    DynamicUser=yes
    Restart=always

    [Install]
    WantedBy=multi-user.target
    UNIT

    cat > /etc/nginx/sites-available/default <<'NGINX'
    server {
        listen 80 default_server;
        root /var/www/html;
        index index.html;

        location /api/ {
            proxy_pass http://127.0.0.1:8080;
        }
    }
    NGINX

    systemctl daemon-reload
    systemctl enable --now api-status
    systemctl enable nginx
    systemctl restart nginx
  USERDATA
  )

  tags = {
    Name = "nginx-alb-${count.index + 1}"
  }
}

# Earlier versions declared the two servers separately.
moved {
  from = aws_instance.nginx_1
  to   = aws_instance.nginx[0]
}

moved {
  from = aws_instance.nginx_2
  to   = aws_instance.nginx[1]
}

# ---------------------------------------------------------------------------
# Application Load Balancer
# ---------------------------------------------------------------------------

resource "aws_lb" "web" {
  name               = "nginx-alb"
  internal           = false
  load_balancer_type = "application"
  security_groups    = [aws_security_group.web.id]
  subnets            = [aws_subnet.public_a.id, aws_subnet.public_b.id]

  tags = {
    Name = "nginx-alb"
  }
}

# ---------------------------------------------------------------------------
# Target Group — HTTP health-checked on port 80
# ---------------------------------------------------------------------------

resource "aws_lb_target_group" "nginx" {
  name     = "nginx-alb-tg"
  port     = 80
  protocol = "HTTP"
  vpc_id   = aws_vpc.main.id

  health_check {
    path                = "/"
    protocol            = "HTTP"
    healthy_threshold   = 2
    unhealthy_threshold = 3
    timeout             = 5
    interval            = 10
  }

  tags = {
    Name = "nginx-alb-tg"
  }
}

# ---------------------------------------------------------------------------
# Register every web server as a target
# ---------------------------------------------------------------------------

resource "aws_lb_target_group_attachment" "nginx" {
  count = var.server_count

  target_group_arn = aws_lb_target_group.nginx.arn
  target_id        = aws_instance.nginx[count.index].id
  port             = 80
}

moved {
  from = aws_lb_target_group_attachment.nginx_1
  to   = aws_lb_target_group_attachment.nginx[0]
}

moved {
  from = aws_lb_target_group_attachment.nginx_2
  to   = aws_lb_target_group_attachment.nginx[1]
}

# ---------------------------------------------------------------------------
# Listener — forward HTTP :80 to the target group
# ---------------------------------------------------------------------------

resource "aws_lb_listener" "http" {
  load_balancer_arn = aws_lb.web.arn
  port              = 80
  protocol          = "HTTP"

  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.nginx.arn
  }
}

# ---------------------------------------------------------------------------
# Outputs
# ---------------------------------------------------------------------------

output "note" {
  value = <<-EOT
    EC2 instances can take 30+ seconds to boot after apply, and Nginx installs
    after that — if HTTP is unreachable, wait and retry.

    The ALB DNS name ends in .elb.spx3.net and resolves only on the cluster
    nodes, so fetch the ALB's public IP with:

      aws elbv2 describe-load-balancers --names nginx-alb \
        --query 'LoadBalancers[0].AvailabilityZones[].LoadBalancerAddresses[].IpAddress' \
        --output text

    Then: curl http://<that-ip>
          curl http://<that-ip>/api/status
  EOT
}

output "alb_name" {
  value = aws_lb.web.name
}

output "alb_arn" {
  value = aws_lb.web.arn
}

output "alb_dns_name" {
  value = aws_lb.web.dns_name
}

output "instance_ids" {
  value = aws_instance.nginx[*].id
}

output "instance_private_ips" {
  value = aws_instance.nginx[*].private_ip
}

output "instance_public_ips" {
  value = aws_instance.nginx[*].public_ip
}

output "placement_group" {
  value = one(aws_placement_group.web[*].name)
}

output "parameter_names" {
  value = [
    aws_ssm_parameter.api_key.name,
    aws_ssm_parameter.api_key_sha256.name,
    aws_ssm_parameter.api_scopes.name,
  ]
}

output "api_key_version" {
  value = aws_ssm_parameter.api_key.version
}
