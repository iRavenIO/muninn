set -eu
remote=":s3,provider=Other,env_auth=true,region=odin,force_path_style=true,no_check_bucket=true,list_version=2,endpoint='$ENDPOINT':me"
r() { rclone --config /dev/null --low-level-retries 1 --retries 1 "$@"; }
mkdir -p tree/b
echo 1 >tree/a
echo 2 >'tree/b/c d+e'
head -c 20000000 /dev/urandom >tree/large
r copy --s3-upload-cutoff 5M tree "$remote/rclone"
r check tree "$remote/rclone" --download
test "$(r lsf -R --files-only "$remote/rclone" | sort | tr '\n' ,)" = 'a,b/c d+e,large,'
r copy "$remote/rclone" back
diff -r tree back
r delete "$remote/rclone"
test -z "$(r lsf -R "$remote/rclone")"
