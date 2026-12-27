#!/bin/sh
# Run: build agent-0.1.12 (git archive of a 0.1.12 commit) and agent-0.1.13 into a folder
# with potluck-agent-downgrade, then: docker run --rm -v <folder>:/in:ro debian:bookworm-slim sh /in/downgrade-node-test.sh
# (the file is copied into <folder> as downgrade-node-test.sh). Not systemd: a stand-in systemctl.
# Inside a throw-away container: a bare node with the 0.1.12 agent, "upgraded" to 0.1.13
# the way the self-updater leaves it, then the real downgrade script.
set -eu
# No systemd in the container: a stand-in systemctl that logs and keeps an "active" flag.
cat > /usr/local/sbin/systemctl <<'S'
#!/bin/sh
echo "systemctl $*" >> /var/log/fake-systemctl.log
case "$1" in
  show) echo Transient=no ;;
  list-units) ;;
  stop) rm -f /run/fake-active ;;
  start) touch /run/fake-active ;;
  is-active) [ -f /run/fake-active ] && echo active || echo inactive ;;
esac
exit 0
S
chmod 755 /usr/local/sbin/systemctl
echo "== 1. install the 0.1.12-shaped node"
install -m 755 /in/agent-0.1.12 /usr/local/bin/potluck-agent
mkdir -p /run/potluck /etc/systemd/system
cat > /etc/systemd/system/potluck-agent.service <<'U'
[Unit]
Description=Potluck agent
[Service]
Type=simple
ExecStart=/usr/local/bin/potluck-agent --potluck 192.0.2.10:3122 --model-source dir:/models --install bare
Restart=always
KillMode=process
[Install]
WantedBy=multi-user.target
U
touch /run/fake-active
echo "installed: $(/usr/local/bin/potluck-agent version)"
echo "== 2. upgrade to 0.1.13 as the self-updater does (rename over the binary, attempt file in the state dir)"
cp /in/agent-0.1.13 /usr/local/bin/potluck-agent.part && chmod 755 /usr/local/bin/potluck-agent.part
mv /usr/local/bin/potluck-agent.part /usr/local/bin/potluck-agent
echo "0.1.13 $(sha256sum /in/agent-0.1.13 | cut -c1-64)" > /run/potluck/update-attempt
echo "after upgrade: $(/usr/local/bin/potluck-agent version), attempt file: $(cat /run/potluck/update-attempt)"
echo "== 3. downgrade, dry run first"
cp /in/agent-0.1.12 /root/potluck-agent-0.1.12
SUM=$(sha256sum /root/potluck-agent-0.1.12 | cut -c1-64)
before=$(find /usr/local/bin /run/potluck /etc/systemd/system -type f -exec sha256sum {} + | sort)
sh /in/potluck-agent-downgrade --dry-run --binary /root/potluck-agent-0.1.12 --release 0.1.12 --sha256 "$SUM"
after=$(find /usr/local/bin /run/potluck /etc/systemd/system -type f -exec sha256sum {} + | sort)
[ "$before" = "$after" ] && echo "dry run: files unchanged" || { echo "DRY RUN CHANGED FILES"; exit 1; }
grep -q stop /var/log/fake-systemctl.log 2>/dev/null && { echo "DRY RUN CALLED systemctl stop"; exit 1; } || echo "dry run: no systemctl stop/start"
echo "== 4. downgrade for real"
sh /in/potluck-agent-downgrade --binary /root/potluck-agent-0.1.12 --release 0.1.12 --sha256 "$SUM"
echo "== 5. result"
echo "agent binary: $(/usr/local/bin/potluck-agent version) sha256 $(sha256sum /usr/local/bin/potluck-agent | cut -c1-64)"
echo "0.1.12 file : sha256 $SUM"
[ "$(/usr/local/bin/potluck-agent version)" = 0.1.12 ] && [ "$(sha256sum /usr/local/bin/potluck-agent | cut -c1-64)" = "$SUM" ] && echo "PASS: binary is the 0.1.12 agent"
[ ! -e /run/potluck/update-attempt ] && echo "PASS: release marker (update-attempt) removed"
echo "kept: $(/usr/local/bin/potluck-agent.pre-downgrade version) as potluck-agent.pre-downgrade"
echo "systemctl calls:"; cat /var/log/fake-systemctl.log
