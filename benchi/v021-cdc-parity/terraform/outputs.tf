output "public_ip" {
  description = "Public IP of the benchmark instance."
  value       = aws_instance.bench.public_ip
}

output "ssh_user" {
  description = "SSH user (Ubuntu default)."
  value       = "ubuntu"
}

output "private_key_pem" {
  description = "The generated SSH private key (PEM). Sensitive."
  value       = tls_private_key.bench.private_key_pem
  sensitive   = true
}

output "ssh_command" {
  description = "One-liner to SSH into the instance."
  value       = "ssh -i ${path.module}/.ssh/conduit-bench.pem ubuntu@${aws_instance.bench.public_ip}"
}

output "disk" {
  description = "Root volume as provisioned, recorded in environment.txt."
  value       = "gp3 throughput_mbps=${local.disk_throughput_mbps} iops=${local.disk_iops} size_gb=${var.disk_size_gb} instance_ebs_baseline_mbps=${data.aws_ec2_instance_type.bench.ebs_performance_baseline_throughput}"
}
