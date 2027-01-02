set -eu
s3() { aws --endpoint-url "$ENDPOINT" "$@"; }
printf 'hello aws' >f.txt
s3 s3 cp --only-show-errors f.txt 's3://me/cli dir/f.txt'
s3 s3 cp --only-show-errors 's3://me/cli dir/f.txt' back.txt
cmp f.txt back.txt
mkdir -p tree/b
echo 1 >tree/a
echo 2 >tree/b/c
s3 s3 sync --only-show-errors tree s3://me/cli-tree
test "$(s3 s3 ls --recursive s3://me/cli-tree/ | wc -l | tr -d ' ')" = 2
s3 s3 sync --only-show-errors s3://me/cli-tree copy
diff -r tree copy
export AWS_CONFIG_FILE="$PWD/config"
aws configure set s3.multipart_threshold 5GB
head -c 20000000 /dev/urandom >large
s3 s3 cp --only-show-errors large s3://me/cli-tree/large
s3 s3 cp --only-show-errors s3://me/cli-tree/large back-large
cmp large back-large
s3 s3 mv --only-show-errors f.txt s3://me/cli-tree/f.txt
s3 s3 rm --only-show-errors --recursive s3://me/cli-tree/
s3 s3 rm --only-show-errors 's3://me/cli dir/f.txt'
test -z "$(s3 s3 ls --recursive s3://me/cli)"
