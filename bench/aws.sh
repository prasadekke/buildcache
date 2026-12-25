#!/usr/bin/env bash
# bench/aws.sh <up|down|status> <statedir> -- the AWS side of a benchmark run.
#
# up creates, in us-east-1: two instances (client, server) in one zone, one
# security group, one IAM role + instance profile, one S3 Standard bucket and
# one S3 Express One Zone bucket. Both instances terminate themselves after
# MAX_MINUTES even if nobody runs down. Every id is written to
# <statedir>/state as it is created, and down deletes only what is listed there.
set -euo pipefail
export AWS_PAGER="" AWS_DEFAULT_REGION=us-east-1
TYPE="${TYPE:-m6i.2xlarge}" MAX_MINUTES="${MAX_MINUTES:-360}" AZ_ID="${AZ_ID:-use1-az6}"
GO_VERSION="${GO_VERSION:-1.26.5}"
cmd="$1" dir="$2"; mkdir -p "$dir"; chmod 700 "$dir"; state="$dir/state"
put() { echo "$1=$2" >>"$state"; printf -v "$1" %s "$2"; echo "$1=$2"; }
[[ -f "$state" ]] && source "$state"

up() {
    [[ ! -f "$state" ]] || { echo "$state exists; run down first" >&2; exit 1; }
    local id="buildcache-bench-$(openssl rand -hex 4)" tag ip ami vpc subnet az
    tag="{Key=Project,Value=buildcache-bench},{Key=Name,Value=$id}"
    ssh-keygen -q -t ed25519 -N '' -C "$id" -f "$dir/key"
    ip="$(curl -fsS https://checkip.amazonaws.com)"
    ami="$(aws ssm get-parameter --name /aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id --query Parameter.Value --output text)"
    vpc="$(aws ec2 describe-vpcs --filters Name=is-default,Values=true --query 'Vpcs[0].VpcId' --output text)"
    read -r subnet az < <(aws ec2 describe-subnets --filters "Name=vpc-id,Values=$vpc" "Name=availability-zone-id,Values=$AZ_ID" --query 'Subnets[0].[SubnetId,AvailabilityZone]' --output text)
    put ID "$id"; put AMI "$ami"; put ZONE "$az"

    aws s3api create-bucket --bucket "$id" >/dev/null; put TAR_BUCKET "$id"
    aws s3api create-bucket --bucket "$id--$AZ_ID--x-s3" --create-bucket-configuration \
        "Location={Type=AvailabilityZone,Name=$AZ_ID},Bucket={DataRedundancy=SingleAvailabilityZone,Type=Directory}" >/dev/null
    put EXPRESS_BUCKET "$id--$AZ_ID--x-s3"

    aws iam create-role --role-name "$id" --tags Key=Project,Value=buildcache-bench --assume-role-policy-document \
        '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}' >/dev/null
    put ROLE "$id"
    aws iam put-role-policy --role-name "$id" --policy-name bench --policy-document "{\"Version\":\"2012-10-17\",\"Statement\":[
        {\"Effect\":\"Allow\",\"Action\":[\"s3:GetObject\",\"s3:PutObject\",\"s3:DeleteObject\",\"s3:ListBucket\",\"s3:AbortMultipartUpload\"],\"Resource\":[\"arn:aws:s3:::$id\",\"arn:aws:s3:::$id/*\"]},
        {\"Effect\":\"Allow\",\"Action\":\"s3express:CreateSession\",\"Resource\":\"arn:aws:s3express:*:*:bucket/$EXPRESS_BUCKET\"}]}"
    aws iam create-instance-profile --instance-profile-name "$id" >/dev/null; put PROFILE "$id"
    aws iam add-role-to-instance-profile --instance-profile-name "$id" --role-name "$id"

    put SG "$(aws ec2 create-security-group --group-name "$id" --description 'temporary buildcache benchmark' --vpc-id "$vpc" --tag-specifications "ResourceType=security-group,Tags=[$tag]" --query GroupId --output text)"
    aws ec2 authorize-security-group-ingress --group-id "$SG" --protocol tcp --port 22 --cidr "$ip/32" >/dev/null
    aws ec2 authorize-security-group-ingress --group-id "$SG" --protocol -1 --source-group "$SG" >/dev/null

    cat >"$dir/user-data" <<UD
#!/bin/bash
shutdown -h +$MAX_MINUTES
echo '$(cat "$dir/key.pub")' >>/home/ubuntu/.ssh/authorized_keys
systemctl disable --now unattended-upgrades apt-daily.timer apt-daily-upgrade.timer
set -e
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq && apt-get install -y -qq git gcc g++ zstd rsync unzip python3 curl
curl -fsSL https://go.dev/dl/go$GO_VERSION.linux-amd64.tar.gz | tar -C /usr/local -xz
ln -sf /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
mkdir /tmp/awscli && cd /tmp/awscli && curl -fsSLO https://awscli.amazonaws.com/awscli-exe-linux-x86_64.zip && unzip -q *.zip && ./aws/install
touch /var/lib/bench-ready
UD
    sleep 12 # a new instance profile takes a few seconds to become usable by EC2
    local role iid
    for role in SERVER CLIENT; do
        iid="$(aws ec2 run-instances --image-id "$ami" --instance-type "$TYPE" --count 1 \
            --subnet-id "$subnet" --security-group-ids "$SG" --associate-public-ip-address \
            --iam-instance-profile "Name=$id" --instance-initiated-shutdown-behavior terminate \
            --metadata-options HttpTokens=required --user-data "file://$dir/user-data" \
            --block-device-mappings 'DeviceName=/dev/sda1,Ebs={VolumeSize=150,VolumeType=gp3,Iops=6000,Throughput=500,DeleteOnTermination=true}' \
            --tag-specifications "ResourceType=instance,Tags=[$tag,{Key=Role,Value=$role}]" "ResourceType=volume,Tags=[$tag]" \
            --query 'Instances[0].InstanceId' --output text)"
        put "${role}_ID" "$iid"
    done
    aws ec2 wait instance-running --instance-ids "$SERVER_ID" "$CLIENT_ID"
    for role in SERVER CLIENT; do
        local v="${role}_ID" pub priv
        read -r pub priv < <(aws ec2 describe-instances --instance-ids "${!v}" --query 'Reservations[0].Instances[0].[PublicIpAddress,PrivateIpAddress]' --output text)
        put "${role}_PUB" "$pub"; put "${role}_PRIV" "$priv"
    done
}

down() {
    [[ -f "$state" ]] || { echo "nothing recorded in $state"; return; }
    local ids rc=0
    # Instances that terminated themselves disappear after a while; asking to
    # terminate those again would be an error.
    ids=($(aws ec2 describe-instances --filters "Name=instance-id,Values=${CLIENT_ID:-none},${SERVER_ID:-none}" \
        Name=instance-state-name,Values=pending,running,stopping,stopped,shutting-down \
        --query 'Reservations[].Instances[].InstanceId' --output text))
    if ((${#ids[@]})); then
        aws ec2 terminate-instances --instance-ids "${ids[@]}" --query 'TerminatingInstances[].[InstanceId,CurrentState.Name]' --output text
        aws ec2 wait instance-terminated --instance-ids "${ids[@]}"
    fi
    [[ -z "${SG:-}" ]] || aws ec2 delete-security-group --group-id "$SG" >/dev/null || rc=1
    if [[ -n "${PROFILE:-}" ]]; then
        aws iam remove-role-from-instance-profile --instance-profile-name "$PROFILE" --role-name "$ROLE" || true
        aws iam delete-instance-profile --instance-profile-name "$PROFILE" || rc=1
    fi
    if [[ -n "${ROLE:-}" ]]; then
        aws iam delete-role-policy --role-name "$ROLE" --policy-name bench || true
        aws iam delete-role --role-name "$ROLE" || rc=1
    fi
    [[ -z "${EXPRESS_BUCKET:-}" ]] || aws s3 rb --force "s3://$EXPRESS_BUCKET" >/dev/null || rc=1
    [[ -z "${TAR_BUCKET:-}" ]] || aws s3 rb --force "s3://$TAR_BUCKET" >/dev/null || rc=1
    if ((rc)); then echo "some deletions failed; state kept in $state" >&2; exit 1; fi
    mv "$state" "$state.deleted"; echo "all recorded resources deleted"
}

status() {
    aws ec2 describe-instances --filters Name=tag:Project,Values=buildcache-bench --query 'Reservations[].Instances[].[InstanceId,State.Name,LaunchTime]' --output text
    aws ec2 describe-security-groups --filters Name=tag:Project,Values=buildcache-bench --query 'SecurityGroups[].GroupId' --output text
    aws ec2 describe-volumes --filters Name=tag:Project,Values=buildcache-bench --query 'Volumes[].[VolumeId,State]' --output text
    aws s3api list-buckets --query 'Buckets[?starts_with(Name,`buildcache-bench-`)].Name' --output text
    aws s3api list-directory-buckets --query 'Buckets[?starts_with(Name,`buildcache-bench-`)].Name' --output text
    aws iam list-roles --query 'Roles[?starts_with(RoleName,`buildcache-bench-`)].RoleName' --output text
}
"$cmd"
