variable "region" {
  description = "AWS region for the benchmark instance."
  type        = string
  default     = "us-west-1"
}

variable "benchmark_name" {
  description = "Suffix for instance/keypair/sg names. Change per benchmark so concurrent runs don't collide."
  type        = string
  default     = "v021-cdc-parity"
}

variable "instance_type" {
  description = "EC2 instance type. Fixed cores matter; pick a c/r/m6i with the core count you want to compare on."
  type        = string
  default     = "c6i.2xlarge" # 8 vCPU / 16 GiB
}

variable "disk_size_gb" {
  description = "Root EBS volume size in GiB (gp3). Every arm writes to it, and the source Postgres keeps its data and retained WAL on it (infra/compose.yml). A Conduit file arm writes about 140 MB/s and can leave tens of GB of unconfirmed WAL. scripts/summarize.py disqualifies any round whose logs say 'No space left on device'."
  type        = number
  default     = 200
}

variable "ssh_cidr" {
  description = "CIDR allowed to SSH into the instance (required; run-aws.sh passes this machine's /32)."
  type        = string
}

variable "benchi_version" {
  description = "benchi release version to install on the instance."
  type        = string
  default     = "0.4.1"
}

variable "disk_throughput_mibps" {
  description = "Root gp3 volume throughput in MiB/s (the unit gp3 uses). Null picks min(2000, the instance type's sustained EBS throughput converted from MB/s to MiB/s). Never set it above the baseline: the instance would burst for 30 minutes a day and then drop, so a run would be measured against a disk limit that changes halfway through."
  type        = number
  default     = null
}

variable "disk_iops" {
  description = "Root gp3 volume IOPS. Null picks min(80000, the instance type's sustained EBS IOPS, 500 per GiB of volume)."
  type        = number
  default     = null
}
