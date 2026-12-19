data "aws_availability_zones" "available" {
  state = "available"
  filter {
    name   = "zone-type"
    values = ["availability-zone"]
  }
}

resource "aws_vpc" "workers" {
  cidr_block           = "10.248.0.0/16"
  enable_dns_support   = true
  enable_dns_hostnames = true
  tags                 = { Name = "${var.pool}-workers" }
}

resource "aws_internet_gateway" "workers" {
  vpc_id = aws_vpc.workers.id
  tags   = { Name = "${var.pool}-workers" }
}

resource "aws_subnet" "public" {
  for_each                = toset(slice(sort(data.aws_availability_zones.available.names), 0, min(3, length(data.aws_availability_zones.available.names))))
  vpc_id                  = aws_vpc.workers.id
  availability_zone       = each.value
  cidr_block              = cidrsubnet(aws_vpc.workers.cidr_block, 8, index(sort(data.aws_availability_zones.available.names), each.value))
  map_public_ip_on_launch = true
  tags                    = { Name = "${var.pool}-${each.value}" }
}

resource "aws_route_table" "public" {
  vpc_id = aws_vpc.workers.id
  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.workers.id
  }
  tags = { Name = "${var.pool}-public" }
}

resource "aws_route_table_association" "public" {
  for_each       = aws_subnet.public
  subnet_id      = each.value.id
  route_table_id = aws_route_table.public.id
}

resource "aws_security_group" "worker" {
  name        = "${var.pool}-worker"
  description = "Disposable workers, outbound network access"
  vpc_id      = aws_vpc.workers.id
  egress {
    description = "GitHub and build dependencies"
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }
}
