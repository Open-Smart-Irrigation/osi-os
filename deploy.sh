#!/bin/sh
# OSI OS - Remote deploy script
# Runs ON THE PI. Downloads OSI OS components from a local HTTP server
# tunnelled through the SSH connection.
#
# Usage (from your dev machine), download first and then run, so a failed
# download fails the SSH command instead of feeding an empty script to sh:
#   ssh -R 9876:localhost:9876 root@<pi-ip> \
#     'curl -fsSL http://127.0.0.1:9876/deploy.sh -o /tmp/osi-os-deploy.sh && sh /tmp/osi-os-deploy.sh; rc=$?; rm -f /tmp/osi-os-deploy.sh; exit "$rc"'
#
# Safety invariant: this script must never overwrite /data/db/farming.db.
# The edge database is live user data and osi-os is the operational source of
# truth. The bundled seed database is only copied when the target DB is absent.

set -eu

PORT="${1:-9876}"
# deploy endpoint begin
if [ "${DEPLOY_OFFLINE_MODE:-0}" = 1 ]; then
    BASE="http://127.0.0.1:$PORT"
else
    BASE="http://localhost:$PORT"
fi
# deploy endpoint end
DB_DIR="/data/db"
DB_PATH="$DB_DIR/farming.db"
# Pick the seed DB from the profile matching the running hardware.
# /proc/device-tree/model is canonical on Raspberry Pi OS / OpenWrt for bcm27xx.
detect_seed_db_rel() {
    model=""
    if [ -r /proc/device-tree/model ]; then
        model=$(tr -d '\0' </proc/device-tree/model 2>/dev/null || true)
    fi
    case "$model" in
        *"Raspberry Pi 5"*)
            echo "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/db/farming.db"
            ;;
        *"Raspberry Pi 4"*|*"Raspberry Pi 400"*|*"Raspberry Pi 3"*|*"Raspberry Pi 2"*)
            echo "conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/db/farming.db"
            ;;
        *"Raspberry Pi Zero"*|*"Raspberry Pi Model"*)
            echo "conf/full_raspberrypi_bcm27xx_bcm2708/files/usr/share/db/farming.db"
            ;;
        *)
            # Unknown model — fall back to bcm2712 (the canonical source-of-truth).
            echo "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/db/farming.db"
            ;;
    esac
}
SEED_DB_REL="$(detect_seed_db_rel)"
TMP_DIR="/tmp/osi-os-deploy.$$"
PAYLOADS_ROOT="/srv/node-red/payloads"
DEPLOY_STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
# The osi-* helper modules are fetched into this deploy's payload, not into
# /srv/node-red: /srv/node-red/<module> is a link into the active payload, and
# flipTo() switches it together with flows.json and the GUI, so every switch
# back to the previous payload also restores the previous modules (#603).
# All of them lead through payloads/active, and a switch is one rename of
# that link, so a kill leaves the old payload or the new one complete.
MODULE_STAGE="$PAYLOADS_ROOT/$DEPLOY_STAMP/modules"
PAYLOAD_KEEP_N="${PAYLOAD_KEEP_N:-5}"
GUI_ROOT="/usr/lib/node-red/gui"
NODE_RED_INIT="/etc/init.d/node-red"
OSI_BOOTSTRAP_INIT="/etc/init.d/osi-bootstrap"
OSI_BOOTSTRAP_STAMP="/etc/osi-bootstrap.done"
CHIRPSTACK_ENV_FILE="/srv/node-red/.chirpstack.env"
# The image ships the bootstrap script in /usr/share/node-red; a stock gateway
# OS install has only the copy this script fetches. osi-bootstrap prefers the
# first that exists, in this order.
BOOTSTRAP_SCRIPT_ROM="/usr/share/node-red/chirpstack-bootstrap.js"
BOOTSTRAP_SCRIPT_FALLBACK="/srv/node-red/chirpstack-bootstrap.js"
# Tracks whether this deploy's staged payload has already been flipped into
# /srv/node-red/flows.json. Set by run_schema_migration() on a successful
# migration (issue #222 / F4 — see there) and consulted by the later
# "Flip payload + local health self-check" block so it never re-flips (or,
# on the no-op path, still flips exactly once).
PAYLOAD_FLIPPED=0
ROLLBACK_RESTORED=0
# osi-server.cloud.firmware_version follows the active payload: written after
# each switch to the new payload, put back before each switch away from it.
DEPLOY_FIRMWARE_VERSION=""
FW_PREV=""
FW_PREV_SET=0
FW_WRITTEN=0
NODE_RED_LOG_MARK=""
DB_MIGRATION_COMMITTED=0
COMMAND_LEDGER_ACTIVATED=0
PREV_CAPTURED=0
DEPLOY_HOLD_SERVICES=0
MIGRATION_RUNNER_AVAILABLE=0
SWAP_JS="$TMP_DIR/deploy-payload-swap.js"
SWAP_ROOT="${SWAP_ROOT:-/srv/node-red}"
COMMAND_LEDGER_INSTALLER="$TMP_DIR/deploy-command-ledger-dependency.js"
COMMAND_LEDGER_STAGE_ROOT="/srv/node-red"
COMMAND_LEDGER_STAGE="$COMMAND_LEDGER_STAGE_ROOT/.osi-command-ledger-stage.$$"
COMMAND_LEDGER_HELPER_SHA256="48ae6cd244908c614d2e0f8d78a60e8a119b64853e2e49cefe5dca1f1bc0f5d8"
COMMAND_LEDGER_PACKAGE_SHA256="3fe84044e9b569cd201d69464e9f579732e856d279d39d6cc5173766fcad6a31"
COMMAND_LEDGER_INDEX_SHA256="55714b863bb05b221fec7dba1fbfed851857cd22c2da732a72f82e723c7af78f"
COMMAND_LEDGER_BINDING_SHA256="3c1422dc8fce813b6f5b9d1b205ca983dd8c487d5b5eebc87802c15ecbf9188d"
NODE_FILES_DIR="${NODE_FILES_DIR:-/srv/node-red/nodes}"
OSI_SQLITE_SERIALIZE_JS_SHA256="89128084cef60fd0f9a1498103a7c36b21fc13a6a391b9316d6987331a5ef570"
OSI_SQLITE_SERIALIZE_HTML_SHA256="2db50d96f7d48d0c2d17ba7c75b3871e1f655e6c4e7dfcb6db5676eda4c4c74b"
DEPLOY_GUI_ARCHIVE_SHA256="9fbcb0c7baeeb9f7a900b97456e4a6b4ccd978e018c8c85de31968926cb36c20"
export SWAP_ROOT

# One deploy at a time. The lock is a link in /var/run (gone after a reboot)
# whose target is the deploy's PID: ln -s creates it or fails in one step. A
# lock whose deploy no longer runs (killed) is taken over with a line that
# says so.
DEPLOY_LOCK="${DEPLOY_LOCK:-/var/run/osi-deploy.lock}"
take_deploy_lock() {
    if ! ln -s "$$" "$DEPLOY_LOCK" 2>/dev/null; then
        dl_pid="$(readlink "$DEPLOY_LOCK" 2>/dev/null || true)"
        if [ -n "$dl_pid" ] && kill -0 "$dl_pid" 2>/dev/null; then
            echo "ERROR: another deploy is running (PID $dl_pid, $DEPLOY_LOCK); refusing before anything is changed" >&2
            return 1
        fi
        echo "WARN: taking over the lock of a deploy that no longer runs (PID ${dl_pid:-unknown})" >&2
        if ! { rm -f "$DEPLOY_LOCK" && ln -s "$$" "$DEPLOY_LOCK"; }; then
            echo "ERROR: could not take the deploy lock $DEPLOY_LOCK; refusing before anything is changed" >&2
            return 1
        fi
    fi
}
release_deploy_lock() {
    [ "$(readlink "$DEPLOY_LOCK" 2>/dev/null || true)" != "$$" ] || rm -f "$DEPLOY_LOCK"
}

# deploy outcome begin
# Only the bundle runner sets DEPLOY_OUTCOME_FILE. The native deploy exit
# contract stays unchanged; an unverified start is explicitly non-success in
# the bundle result (exit_code=3, deploy_exit_code=0).
write_deploy_outcome() {
    [ -n "${DEPLOY_OUTCOME_FILE:-}" ] || return 0
    outcome_rc="$1"
    outcome_code="$outcome_rc"
    outcome_verdict=refused
    outcome_reason="deploy refused before activation; inspect the deploy log"
    if [ "${DEPLOY_HOLD_SERVICES:-0}" = 1 ] || [ "${identityd_deploy_state:-}" = fatal_hold ] || [ "${DEPLOY_OUTCOME_HOLD:-0}" = 1 ]; then
        if [ "${DEPLOY_SERVICE_STATE:-unknown}" = stopped ] && [ "${DEPLOY_IDENTITYD_STATE:-unknown}" = stopped ]; then
            outcome_verdict=hold
            outcome_reason="services held stopped; inspect DEPLOY-HELD and the deploy log"
        else
            outcome_verdict=incomplete-recovery
            outcome_reason="a required service stop was not proven; inspect the deploy log"
        fi
    elif [ "${DEPLOY_RECOVERY_INCOMPLETE:-0}" = 1 ] || [ "${DEPLOY_IDENTITYD_RECOVERY_INCOMPLETE:-0}" = 1 ]; then
        outcome_verdict=incomplete-recovery
        outcome_reason="recovery is incomplete; inspect the deploy log and service state before restarting"
    elif [ "${ROLLBACK_RESTORED:-0}" = 1 ]; then
        outcome_verdict=auto-rollback
        outcome_reason="deploy failed; the compatible previous payload was restored and its readiness confirmed"
    elif [ "$outcome_rc" -eq 0 ] && [ "${DEPLOY_COMPLETED:-0}" = 1 ]; then
        if [ "${PROBE_OK:-}" = 0 ]; then
            outcome_verdict=success
            outcome_reason="activation and local health self-check passed"
        else
            outcome_verdict=unverified
            outcome_code=3
            outcome_reason="the new payload runs but its start could not be verified"
        fi
    elif [ "${PAYLOAD_FLIPPED:-0}" = 1 ] || [ "${DB_MIGRATION_COMMITTED:-0}" = 1 ] || [ "${DEPLOY_ACTIVATION_ATTEMPTED:-0}" = 1 ] || [ "${DEPLOY_LIVE_FILES_PUBLISHED:-0}" = 1 ]; then
        outcome_verdict=failed
        outcome_reason="deploy failed after live-file publication, activation or migration; inspect the deploy log"
    fi
    [ "$outcome_verdict" = success ] || [ "$outcome_code" -ne 0 ] || outcome_code=1
    case "$outcome_verdict" in
        success) outcome_reason_code=verified ;;
        unverified) outcome_reason_code=unverified ;;
        auto-rollback) outcome_reason_code=rollback_verified ;;
        incomplete-recovery) outcome_reason_code=recovery_incomplete ;;
        hold) outcome_reason_code=services_held ;;
        failed) outcome_reason_code=deploy_failed ;;
        *) outcome_reason_code=deploy_refused ;;
    esac
    # Receipts carry codes and fixed messages. Sensitive diagnostics stay in
    # the deploy log, which is never served with the bundle.
    # Read the active stamp without invoking or mutating the swap machinery.
    outcome_active="$(readlink "${SWAP_ROOT:-/srv/node-red}/payloads/active" 2>/dev/null || true)"
    (
        umask 077
        {
            printf 'schema=osi-deploy-result/1\nstate=complete\nexit_code=%s\ndeploy_exit_code=%s\nverdict=%s\n' "$outcome_code" "$outcome_rc" "$outcome_verdict"
            printf 'payload_stamp=%s\nactive_payload_stamp=%s\nbundle_sha256=%s\n' "${DEPLOY_STAMP:-unknown}" "${outcome_active:-unknown}" "${DEPLOY_BUNDLE_SHA256:-unknown}"
            printf 'service_state=%s\nidentityd_state=%s\nreason_code=%s\nreason=%s\n' "${DEPLOY_SERVICE_STATE:-unknown}" "${DEPLOY_IDENTITYD_STATE:-unknown}" "$outcome_reason_code" "$outcome_reason"
        } > "$DEPLOY_OUTCOME_FILE.tmp-$$" && mv "$DEPLOY_OUTCOME_FILE.tmp-$$" "$DEPLOY_OUTCOME_FILE"
    )
}
# deploy outcome end

early_deploy_exit() {
    early_status="$1"
    trap - EXIT INT TERM HUP
    # Stop a held health start before the receipt, so the receipt carries
    # these proofs; cleanup then has nothing left to stop.
    if [ "${HELD_HEALTH_STARTED:-0}" = 1 ]; then
        hold_node_red_stopped || echo "ERROR: cannot prove held health writer stopped" >&2
        DEPLOY_IDENTITYD_STATE=unknown
        if quiesce_identityd_instance; then
            DEPLOY_IDENTITYD_STATE=stopped
        else
            DEPLOY_RECOVERY_INCOMPLETE=1
            echo "ERROR: cannot prove held identityd stopped" >&2
        fi
        HELD_HEALTH_STARTED=0
    fi
    if ! write_deploy_outcome "$early_status"; then
        echo "ERROR: could not persist deploy outcome" >&2
        early_status=1
    fi
    cleanup
    exit "$early_status"
}

cleanup() {
    # The owed health check runs before the later lifecycle trap takes over.
    # Its first held start arms cleanup, so a staging failure also stops it.
    if [ "${HELD_HEALTH_STARTED:-0}" = 1 ]; then
        hold_node_red_stopped || echo "ERROR: cannot prove held health writer stopped" >&2
        quiesce_identityd_instance || echo "ERROR: cannot prove held identityd stopped" >&2
        HELD_HEALTH_STARTED=0
    fi
    # A refusal between staging and the exit handler's takeover (it discards
    # the stage itself) leaves no staged payload behind, nor the links
    # linkNewModules made into it.
    if [ "${DISCARD_STAGE_ON_EXIT:-0}" = 1 ] && [ -n "${DEPLOY_STAMP:-}" ]; then
        swap_call discardPayload "$DEPLOY_STAMP" >/dev/null 2>&1 || true
    fi
    rm -rf "$TMP_DIR"
    rm -rf "$COMMAND_LEDGER_STAGE"
    release_deploy_lock
}
# A signal ends the deploy through its exit path; a handler that only cleaned
# up would let the script run on without its directory. HUP too: a tunnel
# session that dies takes the deploy down through that path, never past it.
trap 'early_deploy_exit $?' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

# command check begin
# Every external command the deploy runs, checked before it changes anything
# (NEW-27: an absent stat(1) stopped every deploy after the first, the retry
# included). The list is the deploy's own commands that both bases carry:
# the stock ChirpStack Gateway OS 4.10.1 and our images; it must stay inside
# scripts/helpers/gateway-base-commands.js (a test checks it). sqlite3 is not
# on a stock base before its first deploy: it is present, or opkg is there to
# install it, and ensure_sqlite3_cli verifies it after the install.
GATEWAY_REQUIRED_COMMANDS="awk basename cat chmod chown cp curl cut date df dirname du grep head id ln logger logread ls mkdir mktemp mv node npm readlink rm rmdir sed sleep sync tail tar touch tr ubus uci uname wc wget"
check_gateway_commands() {
    gcc_missing=""
    for gcc_command in $GATEWAY_REQUIRED_COMMANDS; do
        command -v "$gcc_command" >/dev/null 2>&1 || gcc_missing="$gcc_missing $gcc_command"
    done
    if ! command -v sqlite3 >/dev/null 2>&1 && ! command -v opkg >/dev/null 2>&1; then
        gcc_missing="$gcc_missing sqlite3(or opkg to install it)"
    fi
    if [ -n "$gcc_missing" ]; then
        echo "ERROR: this gateway lacks commands the deploy needs:$gcc_missing; refusing before anything is changed" >&2
        return 1
    fi
}
check_gateway_commands || exit 1
# command check end

# NEW-24: a stock base accepts root over SSH with no password at first boot.
# A warning, never a refusal (a refusal could lock an operator out of an
# upgrade in the field). It reads only whether root's password field in the
# shadow file is empty, and never prints it.
warn_root_password() {
    rp_shadow="${SHADOW_FILE:-/etc/shadow}"
    [ -r "$rp_shadow" ] || return 0
    [ "$(awk -F: '$1 == "root" { print ($2 == "" ? "empty" : "set") }' "$rp_shadow")" = empty ] || return 0
    echo "WARN: root has no password on this gateway: anyone who reaches it over the network can log in as root. Set one now with 'passwd' (README, Path B, Step 1)." >&2
}
warn_root_password

# Advisory only: the operator schedules ChirpStack's separate WAL one-shot.
# Read the header without opening SQLite or creating shared-memory sidecars.
note_chirpstack_wal() {
    if node -e '
        const fs = require("fs");
        const fd = fs.openSync(process.argv[1], "r");
        try {
            const b = Buffer.alloc(20);
            const n = fs.readSync(fd, b, 0, 20, 0);
            process.exitCode = n === 20 && b[18] === 1 && b[19] === 1 ? 3 : 0;
        } finally { fs.closeSync(fd); }
    ' "${OSI_CS_DB:-/srv/chirpstack/chirpstack.sqlite}" 2>/dev/null; then
        :
    else
        ncw_status=$?
        if [ "$ncw_status" = 3 ]; then
            echo "NOTE: ChirpStack SQLite is not on WAL; after operator review, copy scripts/pi/chirpstack-sqlite-wal.sh to /tmp on the gateway, then run: setsid sh /tmp/chirpstack-sqlite-wal.sh --apply > /tmp/cs-wal.log 2>&1 < /dev/null &"
        fi
    fi
    return 0
}

# deploy lock begin
take_deploy_lock || exit 1
# deploy lock end

mkdir -p "$TMP_DIR" /srv/node-red "$PAYLOADS_ROOT" "$DB_DIR"

# The time of a step, to the millisecond, for measuring windows from the
# deploy's own output (BusyBox date has no sub-second field).
deploy_time() {
    node -e 'process.stdout.write(new Date().toISOString())' 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ
}

fetch() {
    local src="$1" dest="$2"
    mkdir -p "$(dirname "$dest")"
    if [ "${DEPLOY_OFFLINE_MODE:-0}" = 1 ]; then
        # -q must be first: ignore ~/.curlrc. Never proxy the verified loopback
        # endpoint, even when the invoking SSH environment supplies proxies.
        curl -q --proxy '' --noproxy '*' -fsSLo "$dest" "$BASE/$src"
    else
        curl -fsSLo "$dest" "$BASE/$src"
    fi
}

file_sha256() {
    node -e 'const c=require("node:crypto"),f=require("node:fs"); process.stdout.write(c.createHash("sha256").update(f.readFileSync(process.argv[1])).digest("hex"));' "$1"
}

# Boot entry points are exchanged as complete files on their destination
# filesystem. In particular a partial download cannot truncate the old init.
publish_boot_file() {
    if node - "$1" "$2" "$3" "${4:-}" <<'NODE'
const fs = require('node:fs');
const path = require('node:path');
const [stage, target, mode, replaces] = process.argv.slice(2);
const expected = Number.parseInt(mode, 8);
const dir = fs.openSync(path.dirname(target), 'r');
try {
  const fd = fs.openSync(stage, 'r');
  try {
    fs.fchmodSync(fd, expected);
    const metadata = fs.fstatSync(fd);
    if (!metadata.isFile() || metadata.size === 0 || (metadata.mode & 0o7777) !== expected) {
      throw new Error('invalid staged boot file: ' + target);
    }
    fs.fsyncSync(fd);
  } finally {
    fs.closeSync(fd);
  }
  const previous = fs.lstatSync(target, { throwIfNoEntry: false }) &&
    target + '.tmp-' + require('node:crypto').randomUUID() + '.previous';
  if (previous) fs.linkSync(target, previous);
  try {
    // With a fourth argument only the file with this SHA-256 is replaced, not one edited in the meantime.
    if (replaces && require('node:crypto').createHash('sha256').update(fs.readFileSync(previous)).digest('hex') !== replaces) {
      throw new Error('changed in the meantime: ' + target);
    }
    fs.renameSync(stage, target);
  } catch (error) {
    if (previous) fs.unlinkSync(previous);
    fs.fsyncSync(dir);
    throw error;
  }
  try {
    fs.fsyncSync(dir);
  } catch (error) {
    if (previous) fs.renameSync(previous, target);
    else fs.unlinkSync(target);
    fs.fsyncSync(dir);
    throw error;
  }
  if (previous) {
    try {
      fs.unlinkSync(previous);
      fs.fsyncSync(dir);
    } catch (error) {
      console.warn('Boot file committed but rollback cleanup failed: ' + error.message);
    }
  }
} finally {
  fs.closeSync(dir);
}
NODE
    then
        DEPLOY_LIVE_FILES_PUBLISHED=1
    else
        return $?
    fi
}

publish_bootstrap_receipt() {
    local script="$1" receipt="$1.atomic-sha256" stage
    stage="$(mktemp "$receipt.osi-stage.XXXXXX")" || return 1
    if ! { file_sha256 "$script" > "$stage" && publish_boot_file "$stage" "$receipt" 644; }; then
        rm -f "$stage"
        return 1
    fi
}

# Live destinations supply a mode and are checked before publication. The
# three-argument form downloads only to private deploy or payload staging.
fetch_required() {
    local label="$1" src="$2" dest="$3" stage= rc=0
    echo "--- $label ---"
    if [ "$#" -gt 3 ]; then
        mkdir -p "${dest%/*}" || return 1
        stage="$(mktemp "$dest.osi-stage.XXXXXX")" || return 1
        fetch "$src" "$stage" || rc=$?
    else
        fetch "$src" "$dest" || rc=$?
    fi
    if [ "$rc" -ne 0 ]; then
        [ -z "${stage:-}" ] || rm -f "$stage"
        echo "ERROR: could not fetch $src (exit $rc)" >&2
        return "$rc"
    fi
    if [ "$#" -gt 3 ]; then
        case "$dest" in
            *.js) node --check < "$stage" || rc=$? ;;
            *.json)
                node -e '
                  const data = JSON.parse(require("node:fs").readFileSync(process.argv[1], "utf8"));
                  const valid = process.argv[2] === "edge-channels.json"
                    ? Array.isArray(data)
                    : data !== null && typeof data === "object" && !Array.isArray(data);
                  if (!valid) throw new Error("unexpected runtime JSON shape");
                ' "$stage" "${dest##*/}" || rc=$?
                ;;
            *) sh -n "$stage" || rc=$? ;;
        esac
        if [ "$rc" -eq 0 ]; then
            publish_boot_file "$stage" "$dest" "$4" || rc=$?
        fi
        rm -f "$stage" || rc=1
        if [ "$rc" -ne 0 ]; then
            echo "ERROR: could not install $src (exit $rc)" >&2
            return "$rc"
        fi
    fi
    echo "OK"
}

# The hotplug hook is intentionally a passive observer: installing it cannot
# manufacture the same-boot marker.  A newly executable hook needs a real
# sysntpd restart so BusyBox starts at stratum 16 and emits an authentic
# callback on its next accepted reply.  Existing executable hooks are left
# running without a disruptive restart on every software deploy.
IRRIGATION_CLOCK_HOOK="${IRRIGATION_CLOCK_HOOK:-/etc/hotplug.d/ntp/70-osi-irrigation-clock}"
IRRIGATION_SYSNTPD_INIT="${IRRIGATION_SYSNTPD_INIT:-/etc/init.d/sysntpd}"
IRRIGATION_NTPD_HOTPLUG="${IRRIGATION_NTPD_HOTPLUG:-/usr/sbin/ntpd-hotplug}"
IRRIGATION_UCI="${IRRIGATION_UCI:-uci}"

# Prints a file's permission bits in octal (e.g. 755). Neither the stock base
# nor our images have stat(1) (NEW-27); node is on every gateway the deploy
# can run on.
file_mode_octal() {
    node -e 'process.stdout.write((require("fs").statSync(process.argv[1]).mode & 0o7777).toString(8))' "$1"
}

install_irrigation_clock_hook() {
    echo "--- Conditional irrigation NTP clock hook ---"
    hook_existed=0
    hook_prior_mode=""
    hook_was_active=0
    if [ -e "$IRRIGATION_CLOCK_HOOK" ]; then
        hook_existed=1
        hook_prior_mode="$(file_mode_octal "$IRRIGATION_CLOCK_HOOK" 2>/dev/null || true)"
        [ -n "$hook_prior_mode" ] || {
            echo "ERROR: could not record existing clock hook mode" >&2
            return 1
        }
        if [ -x "$IRRIGATION_CLOCK_HOOK" ]; then hook_was_active=1; fi
    fi

    restore_inactive_clock_hook() {
        if [ "$hook_existed" = "1" ]; then
            chmod "$hook_prior_mode" "$IRRIGATION_CLOCK_HOOK" 2>/dev/null || true
        else
            rm -f "$IRRIGATION_CLOCK_HOOK"
        fi
    }

    if [ "$hook_was_active" != "1" ]; then
        [ -x "$IRRIGATION_SYSNTPD_INIT" ] || {
            echo "ERROR: conditional irrigation clock hook requires executable $IRRIGATION_SYSNTPD_INIT" >&2
            restore_inactive_clock_hook
            return 1
        }
        [ -x "$IRRIGATION_NTPD_HOTPLUG" ] || {
            echo "ERROR: conditional irrigation clock hook requires executable $IRRIGATION_NTPD_HOTPLUG" >&2
            restore_inactive_clock_hook
            return 1
        }
        "$IRRIGATION_SYSNTPD_INIT" enabled >/dev/null 2>&1 || {
            echo "ERROR: sysntpd is not enabled; refusing to enable it implicitly" >&2
            restore_inactive_clock_hook
            return 1
        }
        ntp_enabled="$("$IRRIGATION_UCI" -q get system.ntp.enabled 2>/dev/null || true)"
        case "$ntp_enabled" in
            0|false|False|FALSE|off|OFF|no|NO)
                echo "ERROR: system.ntp.enabled is explicitly false" >&2
                restore_inactive_clock_hook
                return 1
                ;;
        esac
    fi

    mkdir -p "$(dirname "$IRRIGATION_CLOCK_HOOK")" || return 1
    if ! fetch_required "conditional irrigation NTP clock hook" \
        "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/hotplug.d/ntp/70-osi-irrigation-clock" \
        "/etc/hotplug.d/ntp/70-osi-irrigation-clock"; then
        restore_inactive_clock_hook
        return 1
    fi
    if ! chmod 0755 "$IRRIGATION_CLOCK_HOOK"; then
        echo "ERROR: could not activate conditional irrigation NTP clock hook" >&2
        restore_inactive_clock_hook
        return 1
    fi
    if [ "$hook_was_active" = "1" ]; then
        echo "OK: existing executable clock hook refreshed without sysntpd restart"
        return 0
    fi
    if ! "$IRRIGATION_SYSNTPD_INIT" restart; then
        echo "ERROR: sysntpd restart failed; restoring inactive clock hook for retry" >&2
        restore_inactive_clock_hook
        return 1
    fi
    echo "OK: clock hook activated; waiting for an authentic NTP stratum callback"
}

# The command ledger has a top-level require() on the WATERMARK binding. Keep
# this pair out of the live tree until every candidate file has been fetched,
# pinned, syntax-checked, and loaded in a fresh Node process. The helper itself
# is fetched into the deploy-private directory and checked against an
# independent digest before it is executed.
stage_command_ledger_dependency() {
    echo "--- WATERMARK command-ledger dependency pair (staged) ---"
    # A killed deploy (SIGKILL skips the EXIT trap) leaves its PID-named stage
    # directory behind; remove every earlier one before staging this run.
    rm -rf "$COMMAND_LEDGER_STAGE_ROOT"/.osi-command-ledger-stage.* || return 1
    rm -rf "$COMMAND_LEDGER_STAGE" || return 1
    mkdir -m 700 -p "$COMMAND_LEDGER_STAGE" || return 1
    fetch_required "command-ledger dependency installer" \
        "scripts/deploy-command-ledger-dependency.js" \
        "$COMMAND_LEDGER_INSTALLER" || return 1
    helper_sha256="$(node -e 'const c=require("node:crypto"),f=require("node:fs"); process.stdout.write(c.createHash("sha256").update(f.readFileSync(process.argv[1])).digest("hex"));' "$COMMAND_LEDGER_INSTALLER")"
    [ "$helper_sha256" = "$COMMAND_LEDGER_HELPER_SHA256" ] || {
        echo "ERROR: command-ledger dependency installer SHA-256 mismatch" >&2
        return 1
    }
    fetch_required "osi-command-ledger package.json" \
        "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ledger/package.json" \
        "$COMMAND_LEDGER_STAGE/osi-command-ledger/package.json" || return 1
    fetch_required "osi-command-ledger index.js" \
        "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ledger/index.js" \
        "$COMMAND_LEDGER_STAGE/osi-command-ledger/index.js" || return 1
    fetch_required "osi-watermark-binding canonicalization.js" \
        "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-watermark-binding/canonicalization.js" \
        "$COMMAND_LEDGER_STAGE/osi-watermark-binding/canonicalization.js" || return 1
    install_json="$(printf '{"stageDir":"%s","liveRoot":"%s","deferActivation":true,"expectedHashes":{"packageJson":"%s","ledgerIndex":"%s","bindingCanonicalization":"%s"}}' \
        "$COMMAND_LEDGER_STAGE" "$NODE_RED_ROOT" "$COMMAND_LEDGER_PACKAGE_SHA256" "$COMMAND_LEDGER_INDEX_SHA256" "$COMMAND_LEDGER_BINDING_SHA256")"
    if ! node "$COMMAND_LEDGER_INSTALLER" --install "$install_json"; then
        echo "ERROR: command-ledger dependency staging refused" >&2
        return 1
    fi
    # The installer renames the candidate over the live files and keeps no
    # copy. Taken here, before anything is stopped, this one is the restore
    # source if the activated pair does not load; a deploy that succeeds
    # removes it.
    if ! keep_command_ledger_copy "$NODE_RED_ROOT/.osi-command-ledger-previous.$DEPLOY_STAMP"; then
        echo "ERROR: could not copy the live command-ledger files to $NODE_RED_ROOT/.osi-command-ledger-previous.$DEPLOY_STAMP; refusing the deploy before anything is stopped" >&2
        return 1
    fi
    echo "OK: command-ledger dependency pair staged; activation deferred until schema migration"
}

activate_command_ledger_dependency() {
    if [ "$COMMAND_LEDGER_ACTIVATED" = "1" ]; then
        return 0
    fi
    echo "--- Activate WATERMARK command-ledger dependency pair ---"
    install_json="$(printf '{"stageDir":"%s","liveRoot":"%s","expectedHashes":{"packageJson":"%s","ledgerIndex":"%s","bindingCanonicalization":"%s"}}' \
        "$COMMAND_LEDGER_STAGE" "$NODE_RED_ROOT" "$COMMAND_LEDGER_PACKAGE_SHA256" "$COMMAND_LEDGER_INDEX_SHA256" "$COMMAND_LEDGER_BINDING_SHA256")"
    if ! command_ledger_before="$(command_ledger_live_hashes)"; then
        echo "ERROR: could not read the live command-ledger files before activation; the pair was not activated" >&2
        return 1
    fi
    # The state from before this activation was copied at staging.
    command_ledger_previous="$NODE_RED_ROOT/.osi-command-ledger-previous.$DEPLOY_STAMP"
    # The installer re-verifies the digests, moves the pair into place and
    # loads it in a fresh process; it exits non-zero when any of these fails.
    # This function runs inside "if !" and "|| exit 1", where the shell does
    # not apply set -e, so the status is checked here.
    if ! node "$COMMAND_LEDGER_INSTALLER" --install "$install_json"; then
        echo "ERROR: command-ledger dependency activation failed" >&2
        report_command_ledger_activation_failure "$command_ledger_before" "$command_ledger_previous"
        return 1
    fi
    clear_command_ledger_hold
    COMMAND_LEDGER_ACTIVATED=1
    echo "OK: command-ledger dependency pair activated after schema migration"
}

# One "<file> <sha256|absent>" line per live command-ledger file.
command_ledger_live_hashes() {
    node -e '
        const crypto = require("crypto");
        const fs = require("fs");
        const path = require("path");
        for (const file of ["osi-command-ledger/package.json", "osi-command-ledger/index.js", "osi-watermark-binding/canonicalization.js"]) {
            let hash = "absent";
            try {
                hash = crypto.createHash("sha256").update(fs.readFileSync(path.join(process.argv[1], file))).digest("hex");
            } catch (error) {
                if (error.code !== "ENOENT") throw error;
            }
            console.log(file + " " + hash);
        }
    ' "$NODE_RED_ROOT"
}

# Copies the live command-ledger files to directory $1 and lists the ones
# that do not exist in $1/absent, so a restore can put back their absence. A
# copy that fails part-way is removed.
keep_command_ledger_copy() {
    if ! { rm -rf "${1:?}" && mkdir -p "$1" && : > "$1/absent"; }; then
        rm -rf "${1:?}"
        return 1
    fi
    for ledger_file in osi-command-ledger/package.json osi-command-ledger/index.js osi-watermark-binding/canonicalization.js; do
        if [ -e "$NODE_RED_ROOT/$ledger_file" ]; then
            if ! { mkdir -p "$1/${ledger_file%/*}" && cp -p "$NODE_RED_ROOT/$ledger_file" "$1/$ledger_file"; }; then
                rm -rf "${1:?}"
                return 1
            fi
        elif ! printf '%s\n' "$ledger_file" >> "$1/absent"; then
            rm -rf "${1:?}"
            return 1
        fi
    done
}

# Puts back the state kept in $1: each kept file through a same-directory
# rename, and the absence of each file listed in $1/absent by moving the live
# file into $1/failed. A temporary file left by a failed copy is removed.
restore_command_ledger_copy() {
    for ledger_file in osi-command-ledger/index.js osi-command-ledger/package.json osi-watermark-binding/canonicalization.js; do
        if [ -f "$1/$ledger_file" ]; then
            if ! { cp -p "$1/$ledger_file" "${NODE_RED_ROOT:?}/$ledger_file.osi-restore" &&
                mv -f "${NODE_RED_ROOT:?}/$ledger_file.osi-restore" "$NODE_RED_ROOT/$ledger_file"; }; then
                rm -f "${NODE_RED_ROOT:?}/$ledger_file.osi-restore"
                return 1
            fi
        elif [ -e "$NODE_RED_ROOT/$ledger_file" ] && grep -qx "$ledger_file" "$1/absent" 2>/dev/null; then
            if ! { mkdir -p "$1/failed/${ledger_file%/*}" && mv -f "$NODE_RED_ROOT/$ledger_file" "$1/failed/$ledger_file"; }; then
                return 1
            fi
        fi
    done
}

# True when none of the three command-ledger files exists in the live tree.
command_ledger_none_live() {
    [ ! -e "$NODE_RED_ROOT/osi-command-ledger/package.json" ] &&
        [ ! -e "$NODE_RED_ROOT/osi-command-ledger/index.js" ] &&
        [ ! -e "$NODE_RED_ROOT/osi-watermark-binding/canonicalization.js" ]
}

# Loads the live ledger in a fresh process with the installer's contract.
command_ledger_live_pair_loads() {
    node -e '
        const ledger = require(process.argv[1]);
        if (!ledger || typeof ledger.deduplicatePendingCommand !== "function" || typeof ledger.queueCommandAck !== "function") process.exit(42);
    ' "$NODE_RED_ROOT/osi-command-ledger"
}

# Removes the command-ledger hold marker once a live pair loads.
clear_command_ledger_hold() {
    [ -e "$NODE_RED_ROOT/.osi-command-ledger-hold" ] || return 0
    if rm -f "${NODE_RED_ROOT:?}/.osi-command-ledger-hold"; then
        echo "OK: the command-ledger pair loads; cleared the command-ledger hold"
    else
        echo "WARNING: the command-ledger pair loads, but $NODE_RED_ROOT/.osi-command-ledger-hold could not be removed" >&2
    fi
}

# Run by every deploy before its first fetch: clears an earlier hold whose
# live pair now loads, or says that the gateway is still in it. Never stops
# the deploy.
check_command_ledger_hold() {
    [ -e "$NODE_RED_ROOT/.osi-command-ledger-hold" ] || return 0
    hold_since="$(sed -n 's/^time=//p' "$NODE_RED_ROOT/.osi-command-ledger-hold" 2>/dev/null)"
    hold_reason="$(sed -n 's/^reason=//p' "$NODE_RED_ROOT/.osi-command-ledger-hold" 2>/dev/null)"
    if command_ledger_live_pair_loads >/dev/null 2>&1; then
        if rm -f "${NODE_RED_ROOT:?}/.osi-command-ledger-hold"; then
            echo "OK: the live command-ledger pair loads again; cleared the command-ledger hold recorded at ${hold_since:-an unknown time}"
        else
            echo "WARNING: the live command-ledger pair loads again, but $NODE_RED_ROOT/.osi-command-ledger-hold could not be removed" >&2
        fi
    else
        echo "WARNING: this gateway has been in a command-ledger hold since ${hold_since:-an unknown time} (${hold_reason:-no reason recorded}); the live pair still does not load; the deploy continues, and an activation whose pair loads clears the hold" >&2
    fi
    return 0
}

# The live pair does not load and the state from before this activation
# could not be brought back: stop only, as the other holds in this script do.
# Nothing is disabled at boot; the marker records the hold for the next
# deploy and for the operator.
hold_for_unloadable_command_ledger() {
    if printf 'reason=%s\ntime=%s\ndeploy=%s\ncopy=%s\n' "$1" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "${DEPLOY_STAMP:-unknown}" "$2" \
        > "$NODE_RED_ROOT/.osi-command-ledger-hold"; then
        hold_note="recorded in $NODE_RED_ROOT/.osi-command-ledger-hold"
    else
        hold_note="NOT recorded: $NODE_RED_ROOT/.osi-command-ledger-hold could not be written"
    fi
    if [ "$node_red_restart_needed" = "1" ]; then
        prove_hold_stops || echo "ERROR: a stop this hold relies on could not be proven again; inspect Node-RED and identityd before anything else" >&2
        node_red_restart_needed=0
        identityd_deploy_state="fatal_hold"
        echo "ERROR: the previous payload is held stopped (Node-RED and identityd stay stopped; nothing is disabled, so a reboot or a manual start runs the previous payload beside these files); the hold is $hold_note" >&2
    else
        echo "ERROR: this deploy did not stop Node-RED, which still runs the ledger it loaded at its last start; a restart or reboot loads these files; the hold is $hold_note" >&2
    fi
    echo "ERROR: way out: re-run the deploy; the migration is then a no-op, staging re-validates the pair, the activation retries, and an activation whose pair loads clears the hold. If it fails again, the load error printed above names the cause." >&2
}

# After a failed activation: names each live ledger file, then decides by
# loading the live pair in a fresh process. With no ledger files in place, as
# before this activation, or with a live pair that loads, the deploy's
# existing failure path runs (it restarts the previous payload when the
# database allows it). Otherwise the state kept at staging ($2) is restored,
# absent files included, and checked the same way; only when that fails too
# is the previous payload held stopped.
report_command_ledger_activation_failure() {
    ledger_state_rc=0
    if ! command_ledger_after="$(command_ledger_live_hashes)"; then
        echo "ERROR: could not read every live command-ledger file" >&2
    fi
    node -e '
        const [before, after, packageSha, indexSha, bindingSha] = process.argv.slice(1);
        const candidate = {
            "osi-command-ledger/package.json": packageSha,
            "osi-command-ledger/index.js": indexSha,
            "osi-watermark-binding/canonicalization.js": bindingSha,
        };
        const parse = (text) => Object.fromEntries(text.split("\n").filter(Boolean).map((line) => line.split(" ")));
        const was = parse(before);
        const now = parse(after);
        let moved = false;
        let allCandidate = true;
        let unreadable = false;
        for (const file of Object.keys(candidate)) {
            if (now[file] === undefined) unreadable = true;
            if (now[file] !== was[file]) moved = true;
            if (now[file] !== candidate[file]) allCandidate = false;
            const state = now[file] === undefined ? "unknown (could not be read)"
                : now[file] === "absent" ? "absent"
                    : now[file] === was[file] ? (now[file] === candidate[file] ? "previous, identical to the candidate" : "previous")
                        : now[file] === candidate[file] ? "candidate" : "unknown";
            console.error("ERROR: live command-ledger file " + file + ": " + state);
        }
        process.exit(unreadable ? 1 : !moved ? 0 : (allCandidate ? 3 : 2));
    ' "$1" "$command_ledger_after" "$COMMAND_LEDGER_PACKAGE_SHA256" "$COMMAND_LEDGER_INDEX_SHA256" "$COMMAND_LEDGER_BINDING_SHA256" || ledger_state_rc=$?
    case "$ledger_state_rc" in
        0) echo "ERROR: the previous command-ledger files are still in place" >&2 ;;
        2) echo "ERROR: the activation stopped part-way: the old ledger index with the candidate binding, which the installer proved loadable before moving anything" >&2 ;;
        3) echo "ERROR: the candidate command-ledger pair is in place" >&2 ;;
        *) echo "ERROR: could not determine which command-ledger files are in place" >&2 ;;
    esac
    if command_ledger_none_live; then
        echo "ERROR: no command-ledger files are in place, as before this activation; nothing to restore; the deploy's failure path restarts the previous payload when the database allows it" >&2
        return 0
    fi
    if command_ledger_live_pair_loads; then
        echo "ERROR: the live command-ledger files load in a fresh process; the deploy's failure path restarts the previous payload on them when the database allows it; the state from before this activation is kept in $2" >&2
        clear_command_ledger_hold
        return 0
    fi
    if [ ! -d "$2" ]; then
        echo "ERROR: the live command-ledger files do not load, and no copy of the state from before this activation exists at $2" >&2
    elif ! restore_command_ledger_copy "$2"; then
        echo "ERROR: the live command-ledger files do not load, and restoring the state from before this activation from $2 failed; the copy stays there" >&2
    elif command_ledger_none_live; then
        echo "ERROR: the live command-ledger files did not load; no command-ledger files are in place, as before this activation (the candidate files were moved to $2/failed); the deploy's failure path restarts the previous payload when the database allows it" >&2
        return 0
    elif command_ledger_live_pair_loads; then
        echo "ERROR: the live command-ledger files did not load; restored the state from before this activation from $2, and it loads; the deploy's failure path restarts the previous payload on it when the database allows it" >&2
        clear_command_ledger_hold
        return 0
    else
        echo "ERROR: the live command-ledger files did not load; restored the state from before this activation from $2; it does not load either; the copy stays there" >&2
    fi
    hold_for_unloadable_command_ledger "the live command-ledger pair does not load after a failed activation" "$2"
}

same_fs_or_die() {
    # The switch is one rename, so the payloads root ($2) must be on the
    # filesystem of /srv/node-red ($1). Neither the stock base nor our images have stat(1);
    # node, which the deploy needs anyway, compares the device numbers. A
    # device that cannot be read refuses: the precondition is never assumed.
    if ! fs_devices="$(node -e '
        const fs = require("fs");
        process.stdout.write(process.argv.slice(1).map((p) => String(fs.statSync(p).dev)).join(" "));
    ' "$1" "$2" 2>/dev/null)" || [ -z "$fs_devices" ]; then
        echo "ERROR: could not read the filesystem of $1 and $2; refusing before any file is replaced" >&2
        exit 1
    fi
    if [ "${fs_devices% *}" != "${fs_devices#* }" ]; then
        echo "ERROR: $2 is on a different filesystem than $1; symlink flip would not be atomic." >&2
        exit 1
    fi
}

swap_call() {
    node -e '
      const m = require(process.argv[1]);
      const fn = process.argv[2];
      const args = process.argv.slice(3);
      const out = m[fn](process.env.SWAP_ROOT || "/srv/node-red", ...args);
      if (out === null || out === undefined) process.exit(0);
      if (typeof out === "boolean") process.exit(out ? 0 : 1);
      if (typeof out === "object") process.stdout.write(JSON.stringify(out));
      else process.stdout.write(String(out));
    ' "$SWAP_JS" "$@"
}

run_communication_preflight() {
    echo "--- Communication preflight ---"
    preflight_dir="$TMP_DIR/preflight"
    mkdir -p "$preflight_dir"
    fetch "scripts/verify-communication-contract.js" "$preflight_dir/scripts/verify-communication-contract.js"
    (
        cd "$preflight_dir"
        mkdir -p conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share
        mkdir -p conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share
        mkdir -p conf/full_raspberrypi_bcm27xx_bcm2708/files/usr/share
        mkdir -p conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults
        mkdir -p conf/full_raspberrypi_bcm27xx_bcm2709/files/etc/uci-defaults
        mkdir -p feeds/chirpstack-openwrt-feed/apps/node-red/files
        mkdir -p scripts
        fetch "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json" "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json"
        fetch "conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/flows.json" "conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/flows.json"
        fetch "conf/full_raspberrypi_bcm27xx_bcm2708/files/usr/share/flows.json" "conf/full_raspberrypi_bcm27xx_bcm2708/files/usr/share/flows.json"
        fetch "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults/96_osi_server_config" "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults/96_osi_server_config"
        fetch "conf/full_raspberrypi_bcm27xx_bcm2709/files/etc/uci-defaults/96_osi_server_config" "conf/full_raspberrypi_bcm27xx_bcm2709/files/etc/uci-defaults/96_osi_server_config"
        fetch "feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init" "feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init"
        fetch "feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js" "feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js"
        fetch "scripts/chirpstack-bootstrap.js" "scripts/chirpstack-bootstrap.js"
        fetch "scripts/diagnose-pi-communication.sh" "scripts/diagnose-pi-communication.sh"
        for required in \
            scripts/verify-communication-contract.js \
            conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json \
            conf/full_raspberrypi_bcm27xx_bcm2709/files/usr/share/flows.json \
            conf/full_raspberrypi_bcm27xx_bcm2708/files/usr/share/flows.json \
            conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults/96_osi_server_config \
            conf/full_raspberrypi_bcm27xx_bcm2709/files/etc/uci-defaults/96_osi_server_config \
            feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init \
            feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js \
            scripts/chirpstack-bootstrap.js \
            scripts/diagnose-pi-communication.sh
        do
            [ -s "$required" ] || { echo "ERROR: preflight artifact missing or empty: $required" >&2; exit 1; }
        done
        REPO_ROOT="$preflight_dir" node "$preflight_dir/scripts/verify-communication-contract.js"
    )
    echo "OK"
}

# The version of the tree this deploy installs. It is read from the first-boot
# script that sets osi-server.cloud.firmware_version on a flashed image, so a
# release bump there reaches deployed gateways too. Prints the version, or
# nothing when the file cannot be fetched or holds no plain version string.
# Never fails: a missing version only skips the record step.
read_release_firmware_version() {
    rfv_file="$TMP_DIR/release-version/96_osi_server_config"
    if ! fetch "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults/96_osi_server_config" "$rfv_file" 2>/dev/null; then
        return 0
    fi
    rfv_value="$(sed -n 's/^[[:space:]]*set osi-server\.cloud\.firmware_version=//p' "$rfv_file" 2>/dev/null | head -n 1 | tr -d '\r')"
    case "$rfv_value" in
        [0-9]*.[0-9]*) ;;
        *) return 0 ;;
    esac
    case "$rfv_value" in
        *[!0-9A-Za-z.+-]*) return 0 ;;
    esac
    printf '%s\n' "$rfv_value"
}

# A flashed image enables osi-bootstrap at first boot (uci-defaults
# 95_osi_bootstrap_enable); a stock gateway OS install only gets the init file
# from this script, so enable it here. rc.common enable is idempotent; an
# already enabled service is left alone. A gateway provisioned by hand before
# the service was enabled has a provisioned env file but no stamp; the service
# would rerun chirpstack-bootstrap.js at the next boot, which mints a second
# API key and rewrites the env file. Stamp it with the service's own test so
# the boot run stays a no-op. Never fails the deploy.
enable_osi_bootstrap() {
    if "$OSI_BOOTSTRAP_INIT" enabled >/dev/null 2>&1; then
        echo "OK: osi-bootstrap already enabled"
        return 0
    fi
    if ! "$OSI_BOOTSTRAP_INIT" enable; then
        echo "WARN: could not enable osi-bootstrap; ChirpStack provisioning will not run at boot" >&2
        return 0
    fi
    echo "OK: osi-bootstrap enabled (START=99; provisions ChirpStack at boot until stamped)"
    if [ ! -e "$OSI_BOOTSTRAP_STAMP" ] && \
       grep -q 'CHIRPSTACK_APP_SENSORS=[0-9a-f]\{8\}-' "$CHIRPSTACK_ENV_FILE" 2>/dev/null; then
        if touch "$OSI_BOOTSTRAP_STAMP"; then
            echo "OK: ChirpStack already provisioned; wrote $OSI_BOOTSTRAP_STAMP so the boot run is a no-op"
        else
            echo "WARN: could not write $OSI_BOOTSTRAP_STAMP; osi-bootstrap will rerun chirpstack-bootstrap.js at the next boot" >&2
        fi
    fi
    return 0
}

install_clock_floor() {
    local init=/etc/init.d/osi-clock-floor helper=/usr/libexec/osi-clock-floor links=/etc/rc.d
    command -v fsync >/dev/null || return 1
    fetch_required "Clock checkpoint" "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/libexec/osi-clock-floor" "$helper" 755 || return 1
    fetch_required "Clock service" "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/init.d/osi-clock-floor" "$init" 755 || return 1
    "$init" enable &&
        [ "$(readlink "$links/S15osi-clock-floor")" = ../init.d/osi-clock-floor ] &&
        [ "$(readlink "$links/K89osi-clock-floor")" = ../init.d/osi-clock-floor ] &&
        "$init" start && "$init" running
}

# Match the effective configuration and the one running procd instance.
factory_watchcat() {
    local changes effective
    node -e 'const st = require("node:fs").lstatSync(process.argv[1]); process.exit(st.isFile() && st.nlink === 1 ? 0 : 1)' "$config" || return 1
    [ "$(file_sha256 "$config")" = "$factory" ] || return 1
    [ ! -L "$init" ] && [ -f "$init" ] && [ "$(file_sha256 "$init")" = bcf6e1230539f2ee44ad627b2331b1387a0af88068a57a4d739dd6b61299bcfe ] || return 1
    [ ! -L "$program" ] && [ -f "$program" ] && [ "$(file_sha256 "$program")" = 3b9189ef134b1f7a8bf77643e54d2c1f44674affc375d7451361c9cb7fc37265 ] || return 1
    "$init" enabled || return 1
    changes="$(uci changes watchcat)" && [ -z "$changes" ] || return 1
    effective="$(uci show watchcat)" && [ "$effective" = "watchcat.@watchcat[0]=watchcat
watchcat.@watchcat[0].period='6h'
watchcat.@watchcat[0].mode='ping_reboot'
watchcat.@watchcat[0].pinghosts='8.8.8.8'
watchcat.@watchcat[0].forcedelay='30'" ] || return 1
    watchcat_state factory
}

watchcat_state() {
    local state
    state="$(ubus call service list '{"name":"watchcat"}')" || return 1
    node -e '
        const data = JSON.parse(process.argv[1]);
        const instances = Object.values(data.watchcat?.instances || {});
        const expected = ["/usr/bin/watchcat.sh","ping_reboot","21600","30","8.8.8.8","60","standard","any"];
        const match = instances.length === 1 && instances[0].running === true &&
            JSON.stringify(instances[0].command) === JSON.stringify(expected);
        process.exit((process.argv[2] === "factory" ? match : instances.length === 0) ? 0 : 1);
    ' "$state" "$1"
}

update_watchcat() (
    config=/etc/config/watchcat init=/etc/init.d/watchcat program=/usr/bin/watchcat.sh
    backup=/root/watchcat.factory
    factory=a0d13bff5d150fa9908d373423cedaaa96e13920a66cbcc7f6e06adf691ec299
    fixed=7795899dec1713a156d7f7485660c8001555b5dff8707e9967f72182d1c08ef9
    [ ! -L "$config" ] && [ -f "$config" ] || exit 1
    digest="$(file_sha256 "$config")" || exit 1
    if [ "$digest" = "$fixed" ]; then
        # A power cut between publication and stop may have left a live rule.
        changes="$(uci changes watchcat)" && [ -z "$changes" ] && watchcat_state stopped
        exit $?
    fi
    if [ "$digest" != "$factory" ]; then
        changes="$(uci changes watchcat)" && [ -z "$changes" ] || exit 1
        mode="$(uci get 'watchcat.@watchcat[0].mode' 2>/dev/null)" || exit 1
        case "$mode" in
            ping_reboot) target="$(uci get 'watchcat.@watchcat[0].pinghosts' 2>/dev/null)" &&
                [ -n "$target" ] && [ "$target" != 8.8.8.8 ] || exit 1 ;;
            periodic_reboot|restart_iface|run_script) ;;
            *) exit 1 ;;
        esac
        echo "Watchcat: kept site rule"
        exit 0
    fi
    factory_watchcat || exit 1
    umask 077
    stage="$(mktemp "$config.XXXXXX")" || exit 1
    copy=
    trap 'rm -f "$stage" "$copy"' EXIT
    fetch "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/config/watchcat" "$stage" &&
        [ "$(file_sha256 "$stage")" = "$fixed" ] || exit 1
    [ ! -L "$backup" ] || exit 1
    # Earlier releases wrote this file directly, so a cut could leave half of it.
    if [ ! -e "$backup" ] || { [ -f "$backup" ] && [ "$(file_sha256 "$backup")" != "$factory" ]; }; then
        copy="$(mktemp "$backup.XXXXXX")" && cat "$config" >"$copy" &&
            publish_boot_file "$copy" "$backup" 600 || exit 1
    fi
    [ -f "$backup" ] && [ "$(file_sha256 "$backup")" = "$factory" ] && fsync "$backup" || exit 1
    factory_watchcat && publish_boot_file "$stage" "$config" 600 || exit 1
    "$init" stop && watchcat_state stopped
)

# The broker serves the programs on the gateway. A stock file from 0.8 or 0.9.0 gets this one line
# changed and keeps the rest; it counts from the next normal start of the broker.
update_mosquitto_listener() (
    config=/etc/mosquitto/mosquitto.conf stage= other=0
    fixed08=327971b0fdcdb8dc022042afad966b7d0656f9d5c13142657cfb55a6afce6bde
    fixed09=e0d182b65c14090bcc982ca9ecf864918768aca3013f92f5244152cdfa114cda
    site="this gateway has its own broker setting. Nothing to do if that is intended."
    keep() { echo "Message broker left as it is: $1"; exit 0; }
    trap '[ -z "$stage" ] || rm -f "$stage"' EXIT
    [ ! -L "$config" ] && [ -f "$config" ] || keep "$site"
    digest="$(file_sha256 "$config")" || exit 1
    case "$digest" in
        17a0e0bcaff7c9466c6a8b7e1155929ef21b9de457c22bb255c7d8f87da91cab) fixed=$fixed08 ;;
        8b6377d2b376ef9844b33a009e204ac2405c842ffe33d0381d298eddb457a38b) fixed=$fixed09 ;;
        "$fixed08"|"$fixed09") exit 0 ;;
        *) keep "$site" ;;
    esac
    # With use_uci the package starts the broker on a generated file instead.
    changes="$(uci changes mosquitto)" || exit 1
    [ -z "$changes" ] && [ "$(uci get 'mosquitto.@owrt[0].use_uci' 2>/dev/null)" = 0 ] || keep "$site"
    # Is a client connected to port 1883 (075B) by another address than loopback?
    awk '$2 ~ /:075B$/ && $4 == "01" && $3 !~ /^(0100007F|0+01000000|0+FFFF00000100007F):/ { other = 3 }
        END { exit other }' /proc/net/tcp /proc/net/tcp6 || other=$?
    [ "$other" != 3 ] || keep "another device or program uses it through the network, for example a second LoRaWAN gateway. If that is no longer needed, disconnect it and run the update again."
    [ "$other" = 0 ] || exit 1
    stage="$(mktemp "$config.XXXXXX")" &&
        sed 's/^listener 1883 $/listener 1883 127.0.0.1/' "$config" >"$stage" &&
        [ "$(file_sha256 "$stage")" = "$fixed" ] && publish_boot_file "$stage" "$config" 644 "$digest" &&
        echo "Message broker: changed. From the next restart of the gateway it serves only programs on the gateway itself."
)
# End boot defaults

# tailscale's package init (1.80.3-r1) runs `tailscaled --cleanup` before the
# daemon, with no time limit, at START=80. A cleanup that does not return
# then holds every later boot service, ChirpStack and Node-RED included. The
# OSI copy time-limits that cleanup and starts the service at S99, after
# ChirpStack, Node-RED and osi-bootstrap. It replaces
# the package file only while that file still has the package digest: a
# package that ships a different init brings its own and is left alone.
# Nothing here restarts tailscale, which would drop an operator's session;
# the change applies at the next boot. Never fails the deploy. A refusal or
# a failure leaves the old init untouched and prints one WARN that says the
# boot protection was not installed and why; the closing banner repeats it.
TAILSCALE_INIT="${TAILSCALE_INIT:-/etc/init.d/tailscale}"
TAILSCALE_RC_D="${TAILSCALE_RC_D:-/etc/rc.d}"
TAILSCALE_INIT_SHA256="da01bb4b08ea043301d9b4172eca66b8756f72bd698641bfbcfe84e92082a328"
TAILSCALE_PACKAGE_INIT_SHA256="a874f9fd10321e57b00660af11695618e23fb622bb1a40bcd0d366dad1340e56"

install_tailscale_init() {
    if [ ! -f "$TAILSCALE_INIT" ]; then
        echo "OK: tailscale is not installed"
        return 0
    fi
    tailscale_init_sha="$(file_sha256 "$TAILSCALE_INIT" 2>/dev/null || true)"
    if [ "$tailscale_init_sha" != "$TAILSCALE_INIT_SHA256" ]; then
        if [ "$tailscale_init_sha" != "$TAILSCALE_PACKAGE_INIT_SHA256" ]; then
            tailscale_init_warning="WARN: tailscale boot protection NOT installed: $TAILSCALE_INIT is neither the tailscale 1.80.3-r1 package file nor the OSI copy; the file was left unchanged"
            echo "$tailscale_init_warning" >&2
            return 0
        fi
        # Staged beside the target and complete before one rename replaces the
        # package file, so a deploy cut here leaves the old file or the new.
        tailscale_init_stage="$(mktemp "$TAILSCALE_INIT.osi-stage.XXXXXX")" || {
            tailscale_init_warning="WARN: tailscale boot protection NOT installed: could not stage the OSI init beside $TAILSCALE_INIT; the package file stays"
            echo "$tailscale_init_warning" >&2
            return 0
        }
        tailscale_init_why=""
        if ! fetch "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/init.d/tailscale" "$tailscale_init_stage"; then
            tailscale_init_why="could not download the OSI init"
        elif [ "$(file_sha256 "$tailscale_init_stage")" != "$TAILSCALE_INIT_SHA256" ]; then
            tailscale_init_why="the downloaded init does not match its SHA-256 pin"
        elif ! sh -n "$tailscale_init_stage"; then
            tailscale_init_why="the downloaded init fails the shell syntax check"
        elif ! { chmod 755 "$tailscale_init_stage" && sync && mv -f "$tailscale_init_stage" "$TAILSCALE_INIT"; }; then
            tailscale_init_why="could not replace the package file"
        fi
        if [ -n "$tailscale_init_why" ]; then
            rm -f "$tailscale_init_stage"
            tailscale_init_warning="WARN: tailscale boot protection NOT installed: $tailscale_init_why; the package file stays"
            echo "$tailscale_init_warning" >&2
            return 0
        fi
        sync 2>/dev/null || true
        echo "OK: OSI tailscale init installed (cleanup time-limited, START=99)"
    fi
    tailscale_link_count=0
    tailscale_link_only=""
    for tailscale_link in "$TAILSCALE_RC_D"/S[0-9][0-9]tailscale; do
        if [ -e "$tailscale_link" ] || [ -L "$tailscale_link" ]; then
            tailscale_link_count=$((tailscale_link_count + 1))
            tailscale_link_only="$tailscale_link"
        fi
    done
    if [ "$tailscale_link_count" = 0 ]; then
        # Disabled on purpose stays disabled: only the boot position moves.
        echo "OK: tailscale is disabled at boot; left disabled"
        return 0
    fi
    # One link, as the package leaves it: one rename moves it, so a deploy cut
    # here leaves one link, never two or none. If the rename fails, the steps
    # below try again with a new link.
    if [ "$tailscale_link_count" = 1 ] && [ -L "$tailscale_link_only" ] &&
        [ "$tailscale_link_only" != "$TAILSCALE_RC_D/S99tailscale" ] &&
        mv -f "$tailscale_link_only" "$TAILSCALE_RC_D/S99tailscale"; then
        echo "OK: tailscale starts at S99 from the next boot (after ChirpStack and Node-RED); it was not restarted"
        return 0
    fi
    # Several links: S99 first, so a deploy cut in between leaves two links,
    # never none. An S99 link that is already right is kept; any other is
    # replaced by a rename, since `ln -sf` unlinks before it links. `mv -T`
    # refuses a directory at S99 instead of moving the link into it. The
    # cleanup is best effort: this step never fails the deploy.
    if [ "$(readlink "$TAILSCALE_RC_D/S99tailscale" 2>/dev/null)" != "../init.d/tailscale" ] &&
        ! { ln -sf ../init.d/tailscale "$TAILSCALE_RC_D/.S99tailscale.osi-new" &&
            mv -f -T "$TAILSCALE_RC_D/.S99tailscale.osi-new" "$TAILSCALE_RC_D/S99tailscale"; }; then
        rm -f "$TAILSCALE_RC_D/.S99tailscale.osi-new" 2>/dev/null || :
        tailscale_init_warning="WARN: tailscale boot protection installed, but NOT moved to S99: could not create $TAILSCALE_RC_D/S99tailscale; tailscale keeps its boot position"
        echo "$tailscale_init_warning" >&2
        return 0
    fi
    for tailscale_link in "$TAILSCALE_RC_D"/S[0-9][0-9]tailscale; do
        [ "$tailscale_link" != "$TAILSCALE_RC_D/S99tailscale" ] || continue
        [ -e "$tailscale_link" ] || [ -L "$tailscale_link" ] || continue
        if ! rm -f "$tailscale_link"; then
            tailscale_init_warning="WARN: tailscale boot protection installed at S99, but another boot link stays: $tailscale_link could not be removed; tailscale starts twice at boot until it is"
            echo "$tailscale_init_warning" >&2
            return 0
        fi
    done
    echo "OK: tailscale starts at S99 from the next boot (after ChirpStack and Node-RED); it was not restarted"
}

# Closing-banner note on ChirpStack provisioning for the gateway this ran on.
# It always points at the osi-bootstrap service, never at a bare
# `node chirpstack-bootstrap.js`: a direct run writes no stamp, so the enabled
# service would run the script again at the next boot, mint a second API key
# and rewrite the env file. "Provisioned" uses the service's own test (stamp
# plus a sensors application UUID in the env file).
print_bootstrap_note() {
    if [ -f "$BOOTSTRAP_SCRIPT_FALLBACK" ]; then
        pbn_script="$BOOTSTRAP_SCRIPT_FALLBACK"
    else
        pbn_script="$BOOTSTRAP_SCRIPT_ROM"
    fi
    echo "NOTE: this deploy secures the canonical env file using the /srv/node-red bootstrap copy."
    echo "NOTE: the updated /srv/node-red script updates managed CHIRPSTACK_* keys and preserves other valid UTF-8 env lines."
    echo "NOTE: osi-bootstrap uses the updated /srv/node-red script when its deploy receipt verifies, then the firmware copy."
    if [ -e "$OSI_BOOTSTRAP_STAMP" ] && \
       grep -q 'CHIRPSTACK_APP_SENSORS=[0-9a-f]\{8\}-' "$CHIRPSTACK_ENV_FILE" 2>/dev/null; then
        echo "  NOTE: ChirpStack is provisioned; osi-bootstrap (START=99) rechecks"
        echo "        this at every boot. To re-provision through the service with"
        echo "        the existing API key (service-selected script: $pbn_script):"
        # shellcheck disable=SC2016 # the command is printed for the operator, not run
        printf '        rm -f %s && CHIRPSTACK_API_KEY="$(sed -n '\''s/^CHIRPSTACK_API_KEY=//p'\'' %s | head -1)" %s start\n' \
            "$OSI_BOOTSTRAP_STAMP" "$CHIRPSTACK_ENV_FILE" "$OSI_BOOTSTRAP_INIT"
    elif "$OSI_BOOTSTRAP_INIT" enabled >/dev/null 2>&1; then
        echo "  NOTE: ChirpStack is not provisioned yet. osi-bootstrap (START=99)"
        echo "        runs $pbn_script at the next boot; to provision now run:"
        echo "        $OSI_BOOTSTRAP_INIT start"
        echo "        Do not run the script directly: only the service writes"
        echo "        $OSI_BOOTSTRAP_STAMP, and without it the next boot runs it again."
    else
        echo "  NOTE: osi-bootstrap is not enabled on this gateway. To provision"
        echo "        ChirpStack (runs $pbn_script and writes the stamp):"
        echo "        $OSI_BOOTSTRAP_INIT enable && $OSI_BOOTSTRAP_INIT start"
    fi
}

# /etc/config/osi-server and its section "cloud" exist only where the image's
# uci-defaults script 96_osi_server_config ran at first boot. On a gateway
# installed on a stock base (README "Path B") they are missing, uci cannot
# create a package by "uci set", and the first "uci set osi-server.cloud.*"
# ended the deploy half configured (NEW-23). Where the section is absent the
# deploy runs that same script, from the release, so the defaults have one
# source; where it exists, nothing is changed. The identity it records stays
# empty on a stock base (the identity helper is not installed yet);
# osi-identityd, installed by this deploy, resolves and persists it at its
# first start. firmware_version is left unset until the switch writes it.
ensure_osi_server_config() {
    if uci -q get osi-server.cloud >/dev/null 2>&1; then
        echo "OK: osi-server configuration present; left as it is"
        return 0
    fi
    echo "--- osi-server configuration (absent: created with the image's defaults) ---"
    osc_script="$TMP_DIR/96_osi_server_config"
    if ! fetch "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults/96_osi_server_config" "$osc_script"; then
        echo "ERROR: could not fetch the osi-server defaults script" >&2
        return 1
    fi
    if ! sh "$osc_script" || ! uci -q get osi-server.cloud >/dev/null 2>&1; then
        echo "ERROR: could not create the osi-server configuration section" >&2
        return 1
    fi
    uci -q delete osi-server.cloud.firmware_version 2>/dev/null || true
    uci commit osi-server || { echo "ERROR: could not commit the osi-server configuration; refusing before settings.js is replaced" >&2; return 1; }
    echo "OK: osi-server configuration created"
}

ensure_journal_media_defaults() {
    echo "--- Journal media configuration ---"
    uci -q get osi-server.cloud.journal_photo_cache_bytes >/dev/null 2>&1 || \
        uci set osi-server.cloud.journal_photo_cache_bytes='4294967296'
    uci -q get osi-server.cloud.journal_min_free_bytes >/dev/null 2>&1 || \
        uci set osi-server.cloud.journal_min_free_bytes='4294967296'
    uci -q get osi-server.cloud.journal_media_root >/dev/null 2>&1 || \
        uci set osi-server.cloud.journal_media_root='/data/journal-media'
    uci commit osi-server
    echo "OK"
}

# --- Native sqlite3 (F148) --------------------------------------------------
# On a stock image /srv/node-red/node_modules/sqlite3 is a SYMLINK into the
# opkg package node-red-node-sqlite (conf/*/files/etc/uci-defaults/
# 98_osi_node_red_seed), because that cross-compiled binary is the only
# sqlite3 built for the gateway's CPU. The shipped package-lock.json declares
# sqlite3 as an ordinary REGISTRY dependency, so npm's arborist finds a Link
# where the lockfile says registry, marks the path CHANGE, retires the symlink
# and re-extracts the tarball -- which carries no binary and whose install
# script then runs `prebuild-install -r napi || node-gyp rebuild`. On
# armv7l + musl no prebuilt is published and the gateway has no Python, so
# that exits 1 and the whole deploy stops (re-cut 9 on the Pi 4B rehearsal
# gateway, 2026-09-17). The osi-* modules survive the same run because the
# lockfile declares THEM as links too ("file:" deps).
#
# npm leaves a REAL directory holding the locked version alone, so deploy.sh
# materialises the symlink into a real directory before npm runs. Every claim
# above is exercised against real npm in scripts/test-deploy-native-sqlite3.js,
# which also runs these functions' shell text verbatim.
NODE_RED_ROOT="/srv/node-red"
# The one place this path is written: 98_osi_node_red_seed copies the module
# from here, and deploy.sh restores from here when the path under node_modules
# is empty.
NATIVE_SQLITE3_FIRMWARE_DIR="/usr/lib/node/node-red/node_modules/node-red-node-sqlite/node_modules/sqlite3"
NATIVE_ARCH="$(uname -m 2>/dev/null || echo unknown)"
MUSL_LOADER_GLOB="/lib/ld-musl-*.so.1"

# Requires the sqlite3 module at $1 (an absolute path, or a bare specifier
# resolved from the current directory) and opens :memory: with it. Errors go to
# stderr; callers that tolerate a failure redirect it.
native_sqlite3_dir_loads() {
    node -e '
      const target = process.argv[1];
      const sqlite3 = require(target);
      const db = new sqlite3.Database(":memory:", function (err) {
        if (err) {
          console.error("sqlite3 could not open :memory: -- " + (err && err.message ? err.message : err));
          process.exit(1);
        }
        db.close(function () { process.exit(0); });
      });
    ' "$1" >/dev/null
}

native_build_toolchain_present() {
    if ! command -v python3 >/dev/null 2>&1 && ! command -v python >/dev/null 2>&1; then
        return 1
    fi
    if ! command -v make >/dev/null 2>&1; then
        return 1
    fi
    if ! command -v cc >/dev/null 2>&1 && ! command -v gcc >/dev/null 2>&1; then
        return 1
    fi
    return 0
}

# True when npm could not possibly install sqlite3 on this gateway: 32-bit arm
# with musl is the one combination sqlite3 5.x publishes no napi prebuilt for
# (it ships linux-arm/glibc, linuxmusl-arm64 and friends), so the only route
# left is a local node-gyp build, which needs a toolchain the image does not
# carry.
native_sqlite3_reinstall_impossible() {
    case "$NATIVE_ARCH" in
        arm|armv6l|armv7l|armv8l) ;;
        *) return 1 ;;
    esac
    nsri_musl=0
    for nsri_loader in $MUSL_LOADER_GLOB; do
        if [ -e "$nsri_loader" ]; then
            nsri_musl=1
        fi
    done
    if [ "$nsri_musl" != "1" ]; then
        return 1
    fi
    if native_build_toolchain_present; then
        return 1
    fi
    return 0
}

# Native sqlite3 recovery. The preflight runs before the first deploy write.
# It may restore a scanner-validated interrupted swap or clear a rollback
# directory proven to hold only owner metadata; either way it stops before the
# ordinary deploy writes and the deploy has to be run again. A rollback
# directory left by a restore that found its destination occupied is kept,
# and every later deploy refuses until it is inspected. Deploy also refuses,
# before any change, while a seed rollback entry exists; the seed refuses a
# deploy one the same way. Materialisation repairs a broken real directory or
# a symlink from the firmware module before npm runs, keeps the old entry in a
# marked rollback directory until the new one passes the lockfile pin and
# opens :memory:, and refuses npm when a known broken directory could not be
# repaired.

native_sqlite3_report_paths() {
    for ns_report in "$@"; do
        if [ -L "$ns_report" ]; then ns_kind=symlink
        elif [ -d "$ns_report" ]; then ns_kind=directory
        elif [ -f "$ns_report" ]; then ns_kind=file
        elif [ -p "$ns_report" ]; then ns_kind=fifo
        elif [ -e "$ns_report" ]; then ns_kind=other
        else ns_kind=absent
        fi
        echo "STATE: $ns_kind $ns_report" >&2
    done
}

native_sqlite3_pkg_version() {
    node -p 'JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")).version || ""' "$1/package.json" 2>/dev/null || true
}

native_sqlite3_exact_file() {
    [ -f "$1" ] && [ ! -L "$1" ] || return 1
    node -e 'const f=require("fs"); const b=f.readFileSync(process.argv[1]); if (!b.equals(Buffer.from(process.argv[2]+"\n"))) process.exit(1)' "$1" "$2"
}

native_sqlite3_present() {
    [ -e "$1" ] || [ -L "$1" ]
}

native_sqlite3_id() {
    node -p 'const s=require("fs").lstatSync(process.argv[1],{bigint:true}); [s.dev,s.ino].join(":")' "$1" 2>/dev/null
}

native_sqlite3_new_exact_file() {
    native_new_path="$1"
    native_new_value="$2"
    native_sqlite3_present "$native_new_path" && return 1
    node -e 'const f=require("fs"),c=f.constants; const p=process.argv[1],v=process.argv[2]+"\n"; const fd=f.openSync(p,c.O_WRONLY|c.O_CREAT|c.O_EXCL|c.O_NOFOLLOW,0o600); try { f.writeFileSync(fd,v); } finally { f.closeSync(fd); }' "$native_new_path" "$native_new_value" || return 1
    native_sqlite3_exact_file "$native_new_path" "$native_new_value"
}

# True for a regular file holding a strict prefix (possibly empty) of the
# owner line: what an interrupted owner write leaves behind.
native_sqlite3_owner_prefix() {
    [ -f "$1" ] && [ ! -L "$1" ] || return 1
    node -e 'const b=require("fs").readFileSync(process.argv[1]); const w=Buffer.from(process.argv[2]+"\n"); if (!(b.length < w.length && b.equals(w.subarray(0, b.length)))) process.exit(1)' "$1" "$2"
}

native_sqlite3_restore_original() {
    native_restore_o="$1"
    native_restore_d="$2"
    if ! native_sqlite3_present "$native_restore_o" || native_sqlite3_present "$native_restore_d"; then
        echo "ERROR: sqlite3 restore needs an original and vacant destination" >&2
        native_sqlite3_report_paths "$native_restore_o" "$native_restore_d"
        return 1
    fi
    native_restore_id="$(native_sqlite3_id "$native_restore_o")"
    if [ -z "$native_restore_id" ]; then
        echo "ERROR: cannot identify sqlite3 original before restore: $native_restore_o" >&2
        return 1
    fi
    if ! mv "$native_restore_o" "$native_restore_d"; then
        echo "ERROR: sqlite3 restore command failed; inspect surviving paths" >&2
        native_sqlite3_report_paths "$native_restore_o" "$native_restore_d" "$native_restore_d/original"
        return 1
    fi
    if native_sqlite3_present "$native_restore_o" || ! native_sqlite3_present "$native_restore_d" ||
       [ "$(native_sqlite3_id "$native_restore_d")" != "$native_restore_id" ]; then
        echo "ERROR: sqlite3 restore identity differs; retained rollback marker for inspection" >&2
        native_sqlite3_report_paths "$native_restore_o" "$native_restore_d" "$native_restore_d/original"
        return 1
    fi
    return 0
}

# Refuses while any seed rollback entry exists. Otherwise sets NS_B to the
# single rollback directory, NS_B_EXACT=1 when its owner line is complete, and
# NS_B_META=1 when it holds no original.
native_sqlite3_scan_backup() {
    NS_B=''
    NS_B_META=0
    NS_B_EXACT=0
    ns_root="$NODE_RED_ROOT/node_modules"
    # Deploy never recovers a seed rollback. Its original may be inside it, or
    # nested in the final path after an occupied restore, so an entry of that
    # name, of any type, stops deploy before it moves or deletes anything.
    for ns_f in "$ns_root"/.osi-sqlite3-seed-rollback.*; do
        native_sqlite3_present "$ns_f" || continue
        echo "ERROR: seed sqlite3 rollback present: $ns_f; deploy leaves sqlite3 for the seed or an operator to resolve" >&2
        native_sqlite3_report_paths "$ns_f" "$ns_root/sqlite3" "$ns_root/sqlite3/original"
        return 1
    done
    for ns_b in "$ns_root"/.osi-sqlite3-rollback.*; do
        native_sqlite3_present "$ns_b" || continue
        if [ -n "$NS_B" ] || [ ! -d "$ns_b" ] || [ -L "$ns_b" ]; then
            echo "ERROR: ambiguous sqlite3 rollback entry: $ns_b" >&2
            return 1
        fi
        for ns_child in "$ns_b"/* "$ns_b"/.[!.]* "$ns_b"/..?*; do
            native_sqlite3_present "$ns_child" || continue
            case "$ns_child" in
                "$ns_b/.owner")
                    if [ ! -f "$ns_child" ] || [ -L "$ns_child" ]; then
                        echo "ERROR: invalid sqlite3 rollback owner type: $ns_child" >&2
                        return 1
                    fi
                    ;;
                "$ns_b/original")
                    if [ ! -d "$ns_child" ] && [ ! -L "$ns_child" ]; then
                        echo "ERROR: invalid sqlite3 original type: $ns_child" >&2
                        return 1
                    fi
                    ;;
                *) echo "ERROR: unknown sqlite3 rollback child: $ns_child" >&2; return 1 ;;
            esac
        done
        ns_b_exact=0
        if native_sqlite3_exact_file "$ns_b/.owner" 'osi-sqlite3-deploy-v2'; then
            ns_b_exact=1
        elif native_sqlite3_present "$ns_b/original" ||
             { native_sqlite3_present "$ns_b/.owner" &&
               ! native_sqlite3_owner_prefix "$ns_b/.owner" 'osi-sqlite3-deploy-v2'; }; then
            # The owner line is complete before anything moves into the backup,
            # so only an absent or truncated owner beside no original is ours.
            echo "ERROR: unowned sqlite3 rollback entry: $ns_b" >&2
            return 1
        fi
        NS_B_EXACT="$ns_b_exact"
        NS_B_META=0
        if ! native_sqlite3_present "$ns_b/original"; then NS_B_META=1; fi
        NS_B="$ns_b"
    done
    return 0
}

# Removes a rollback directory the scan proved to hold at most owner metadata.
# rmdir refuses a directory that gained any other entry since that scan.
native_sqlite3_clear_metadata_backup() {
    if ! rm -f "$NS_B/.owner" || ! rmdir "$NS_B" || native_sqlite3_present "$NS_B"; then
        echo "ERROR: metadata-only sqlite3 rollback cleanup failed or was partial; inspect $NS_B" >&2
        native_sqlite3_report_paths "$NS_B" "$NS_B/.owner"
        return 1
    fi
    return 0
}

# Removes rollback directory $1 in the reverse of the order it was filled:
# the original, then the owner line, then the directory. A plain rm -rf
# follows readdir order, and power lost after it unlinked .owner but before
# it finished the original leaves an unowned rollback that every later deploy
# and seed refuses. Cut short here, the directory still reads as owned, or as
# owner metadata only. rmdir refuses an entry this tool did not put there.
native_sqlite3_remove_backup() {
    rm -rf "$1/original" && rm -f "$1/.owner" && rmdir "$1"
}

native_sqlite3_owned_final() {
    ns_final="$NODE_RED_ROOT/node_modules/sqlite3"
    [ -d "$ns_final" ] && [ ! -L "$ns_final" ] || return 1
    native_sqlite3_exact_file "$ns_final/.osi-sqlite3-candidate-owner" "$1"
}

native_sqlite3_recovery_lock() {
    NS_LOCKED=''
    ns_lock="$TMP_DIR/preflight-package-lock.json"
    if ! fetch 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/package-lock.json' "$ns_lock"; then
        echo 'ERROR: could not fetch the shipped package-lock.json for sqlite3 recovery' >&2
        return 1
    fi
    if ! NS_LOCKED="$(node -p 'const l=JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")); const p=(l.packages&&l.packages["node_modules/sqlite3"])||{}; p.version||""' "$ns_lock" 2>/dev/null)"; then
        echo 'ERROR: shipped package-lock.json is not valid JSON during sqlite3 recovery' >&2
        return 1
    fi
    if [ -z "$NS_LOCKED" ]; then
        echo 'ERROR: shipped package-lock.json has no sqlite3 pin during recovery' >&2
        return 1
    fi
    return 0
}

native_sqlite3_recover_early() {
    ns_d="$NODE_RED_ROOT/node_modules/sqlite3"
    ns_o="$NS_B/original"
    if [ "$NS_B_META" = 1 ] && ! native_sqlite3_owned_final "$NS_B"; then
        # Nothing is left in this backup and the final path is not its
        # candidate: the old-path rename never ran, or an earlier rollback
        # already put the original back. Only owner metadata remains.
        # A restore into an occupied final path moves the original to
        # $ns_d/original instead. That backup stays as the record of the
        # refused restore: clearing it would let the next ordinary repair
        # move the occupant, with the original inside, into a new backup and
        # delete it.
        if native_sqlite3_present "$ns_d/original"; then
            echo "ERROR: $ns_d/original is present beside metadata-only rollback $NS_B; an earlier restore may have nested the old module there; preserving both for inspection" >&2
            native_sqlite3_report_paths "$NS_B" "$ns_d" "$ns_d/original"
            return 1
        fi
        native_sqlite3_clear_metadata_backup || return 1
        if native_sqlite3_present "$ns_d"; then
            echo "WARN: cleared metadata-only sqlite3 rollback; $ns_d was not touched; retry deploy" >&2
        else
            echo 'WARN: cleared marker-only sqlite3 rollback; retry deploy' >&2
        fi
        return 1
    fi
    if [ "$NS_B_EXACT" != 1 ]; then
        echo "ERROR: sqlite3 rollback owner metadata is incomplete beside an owned final: $NS_B" >&2
        return 1
    fi
    if native_sqlite3_present "$ns_o" && ! native_sqlite3_present "$ns_d"; then
        native_sqlite3_restore_original "$ns_o" "$ns_d" || return 1
        if ! native_sqlite3_remove_backup "$NS_B"; then
            echo "ERROR: sqlite3 rollback cleanup failed; inspect surviving paths in $NS_B" >&2
            return 1
        fi
        echo "WARN: restored interrupted sqlite3 swap at $ns_d; retry deploy" >&2
        return 1
    fi
    if ! native_sqlite3_present "$ns_d"; then
        echo "ERROR: sqlite3 rollback state is not recognised: $NS_B" >&2
        return 1
    fi
    if ! native_sqlite3_owned_final "$NS_B"; then
        echo "ERROR: sqlite3 final path is not owned by rollback $NS_B; preserving both" >&2
        return 1
    fi
    native_sqlite3_recovery_lock || return 1
    if [ "$(native_sqlite3_pkg_version "$ns_d")" = "$NS_LOCKED" ] && native_sqlite3_dir_loads "$ns_d" >/dev/null 2>&1; then
        if ! native_sqlite3_remove_backup "$NS_B"; then
            echo "ERROR: verified sqlite3 is installed but old backup cleanup partially failed; inspect $NS_B" >&2
            return 1
        fi
        if ! rm -f "$ns_d/.osi-sqlite3-candidate-owner"; then
            echo "ERROR: verified sqlite3 orphan marker cleanup failed: $ns_d" >&2
            return 1
        fi
        echo "WARN: verified interrupted sqlite3 promotion; retry deploy" >&2
        return 1
    fi
    if ! rm -rf "$ns_d" || native_sqlite3_present "$ns_d"; then
        echo "ERROR: promoted sqlite3 removal failed or was partial; inspect $ns_d and $NS_B" >&2
        return 1
    fi
    if native_sqlite3_present "$ns_o"; then
        native_sqlite3_restore_original "$ns_o" "$ns_d" || return 1
    fi
    if ! native_sqlite3_remove_backup "$NS_B"; then
        echo "ERROR: sqlite3 rollback cleanup may be partial; inspect $NS_B" >&2
        return 1
    fi
    echo "ERROR: invalid interrupted sqlite3 candidate rolled back; retry deploy" >&2
    return 1
}

native_sqlite3_rollback_failed_final() {
    native_failed_b="$1"
    native_failed_d="$NODE_RED_ROOT/node_modules/sqlite3"
    if [ -z "$NS_LOCKED" ] ||
       ! native_sqlite3_exact_file "$native_failed_b/.owner" 'osi-sqlite3-deploy-v2' ||
       ! native_sqlite3_owned_final "$native_failed_b"; then
        echo "ERROR: failed final sqlite3 is not owned by this validated attempt; inspect $native_failed_b and $native_failed_d" >&2
        return 1
    fi
    if ! rm -rf "$native_failed_d" || native_sqlite3_present "$native_failed_d"; then
        echo "ERROR: failed final sqlite3 removal may be partial; inspect $native_failed_d and $native_failed_b" >&2
        return 1
    fi
    if native_sqlite3_present "$native_failed_b/original"; then
        native_sqlite3_restore_original "$native_failed_b/original" "$native_failed_d" || return 1
    fi
    if ! native_sqlite3_remove_backup "$native_failed_b"; then
        echo "ERROR: sqlite3 rollback cleanup may be partial: $native_failed_b" >&2
        return 1
    fi
    echo 'ERROR: failed final sqlite3 rolled back using the validated attempt pin; retry deploy' >&2
    return 1
}

native_sqlite3_unrepaired() {
    echo "WARN: sqlite3 was not repaired: $1" >&2
    if [ "$2" = 1 ] || native_sqlite3_reinstall_impossible; then
        echo 'ERROR: refusing to continue to npm with an unrepaired sqlite3 path' >&2
        return 1
    fi
    echo 'SKIP: npm may replace or supply sqlite3; post-npm verification remains required'
    return 0
}

run_native_sqlite3_preflight() {
    echo '--- Native sqlite3 preflight ---'
    NS_LOCKED=''
    native_sqlite3_scan_backup || return 1
    if [ -n "$NS_B" ]; then
        # This is the only preflight path allowed to restore a module or clear
        # a rollback directory. It always stops before the ordinary deploy
        # writes and requires a retry.
        native_sqlite3_recover_early
        return 1
    fi
    nsp_installed="$NODE_RED_ROOT/node_modules/sqlite3"
    if native_sqlite3_present "$nsp_installed" &&
       [ ! -d "$nsp_installed" ] && [ ! -L "$nsp_installed" ]; then
        echo "ERROR: unexpected sqlite3 destination type before deploy writes: $nsp_installed" >&2
        return 1
    fi
    if [ -d "$nsp_installed" ] && [ ! -L "$nsp_installed" ] && native_sqlite3_present "$nsp_installed/.osi-sqlite3-candidate-owner"; then
        nsp_marker="$nsp_installed/.osi-sqlite3-candidate-owner"
        if [ ! -f "$nsp_marker" ] || [ -L "$nsp_marker" ]; then
            echo "ERROR: invalid orphan sqlite3 candidate marker: $nsp_marker" >&2
            return 1
        fi
        nsp_named="$(cat "$nsp_marker" 2>/dev/null || true)"
        case "$nsp_named" in "$NODE_RED_ROOT/node_modules"/.osi-sqlite3-rollback.*) ;; *) echo 'ERROR: invalid orphan sqlite3 backup name' >&2; return 1 ;; esac
        if native_sqlite3_present "$nsp_named" || ! native_sqlite3_exact_file "$nsp_marker" "$nsp_named"; then
            echo 'ERROR: orphan sqlite3 marker does not name an absent owned backup' >&2
            return 1
        fi
        native_sqlite3_recovery_lock || return 1
        if [ "$(native_sqlite3_pkg_version "$nsp_installed")" != "$NS_LOCKED" ] || ! native_sqlite3_dir_loads "$nsp_installed" >/dev/null 2>&1; then
            echo 'ERROR: orphan-marked sqlite3 failed pin/load validation; retaining it' >&2
            return 1
        fi
        if ! rm -f "$nsp_marker"; then
            echo "ERROR: could not remove verified orphan marker: $nsp_marker" >&2
            return 1
        fi
    fi
    nsp_which=installed
    nsp_pkg=''
    # A dangling symlink is not a module. As at P, it falls through to the
    # firmware version, which is the one materialisation would install.
    if [ -e "$nsp_installed" ]; then
        nsp_pkg="$nsp_installed/package.json"
    elif [ -d "$NATIVE_SQLITE3_FIRMWARE_DIR" ] && [ ! -L "$NATIVE_SQLITE3_FIRMWARE_DIR" ]; then
        nsp_which=firmware
        nsp_pkg="$NATIVE_SQLITE3_FIRMWARE_DIR/package.json"
    fi
    if [ -z "$nsp_pkg" ]; then
        echo 'SKIP: no sqlite3 module or firmware source; npm install will provide one'
        return 0
    fi
    nsp_lock="$TMP_DIR/preflight-package-lock.json"
    if ! fetch 'conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/package-lock.json' "$nsp_lock"; then
        echo 'ERROR: could not fetch the shipped package-lock.json for the sqlite3 preflight; refusing to start the deploy; nothing has been changed' >&2
        return 1
    fi
    if ! NS_LOCKED="$(node -p 'const l = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")); const p = (l.packages && l.packages["node_modules/sqlite3"]) || {}; p.version || ""' "$nsp_lock" 2>/dev/null)"; then
        echo 'ERROR: the shipped package-lock.json is not valid JSON; refusing to start the deploy; nothing has been changed' >&2
        return 1
    fi
    nsp_have="$(native_sqlite3_pkg_version "$(dirname "$nsp_pkg")")"
    if [ -z "$NS_LOCKED" ]; then
        echo 'WARN: the shipped package-lock.json pins no sqlite3 version; skipping the preflight'
        return 0
    fi
    if [ -z "$nsp_have" ]; then
        echo "WARN: could not read the $nsp_which sqlite3 version from $nsp_pkg; skipping the preflight"
        return 0
    fi
    if [ "$nsp_have" = "$NS_LOCKED" ]; then
        echo "OK: $nsp_which sqlite3 $nsp_have matches the shipped lockfile"
        return 0
    fi
    if native_sqlite3_reinstall_impossible; then
        echo "ERROR: this gateway's $nsp_which sqlite3 is $nsp_have but the shipped package-lock.json pins sqlite3 $NS_LOCKED." >&2
        echo "ERROR: npm would have to install sqlite3 itself, and on $NATIVE_ARCH + musl no sqlite3 prebuilt is published and this gateway has no build toolchain, so that can only fail." >&2
        echo "ERROR: refusing to start the deploy; nothing has been changed. Ship an image whose node-red-node-sqlite provides sqlite3 $NS_LOCKED, or pin the lockfile back to $nsp_have." >&2
        return 1
    fi
    echo "WARN: the $nsp_which sqlite3 $nsp_have differs from the locked $NS_LOCKED; npm will install it, which needs registry access and a prebuilt for this platform"
    return 0
}

materialize_native_sqlite3() {
    echo '--- Native sqlite3 module (materialise before npm) ---'
    mns_modules="$NODE_RED_ROOT/node_modules"
    mns_path="$mns_modules/sqlite3"
    native_sqlite3_scan_backup || return 1
    if [ -n "$NS_B" ]; then
        echo "ERROR: sqlite3 rollback appeared after preflight: $NS_B" >&2
        return 1
    fi
    for mns_stale in "$mns_modules"/.osi-sqlite3-stage.*; do
        native_sqlite3_present "$mns_stale" || continue
        if [ ! -d "$mns_stale" ] || [ -L "$mns_stale" ]; then
            echo "ERROR: unexpected sqlite3 stage type: $mns_stale" >&2
            return 1
        fi
        echo "WARN: removing a staging directory left behind by an interrupted deploy: $mns_stale" >&2
        if ! rm -rf "$mns_stale" || native_sqlite3_present "$mns_stale"; then
            echo "ERROR: sqlite3 stage cleanup failed or was partial: $mns_stale" >&2
            return 1
        fi
    done
    mns_broken_real=0
    mns_source=''
    if [ -L "$mns_path" ]; then
        mns_source="$(readlink -f "$mns_path" 2>/dev/null || true)"
        if [ -z "$mns_source" ] || [ ! -d "$mns_source" ]; then
            echo "WARN: dangling symlink at $mns_path; it does not resolve to a sqlite3 module" >&2
            mns_source=''
        elif [ "$mns_source" != "$NATIVE_SQLITE3_FIRMWARE_DIR" ]; then
            echo "NOTE: resolved sqlite3 symlink source is noncanonical: $mns_source" >&2
        fi
    elif [ -d "$mns_path" ]; then
        if native_sqlite3_dir_loads "$mns_path" >/dev/null 2>&1; then
            echo "OK: $mns_path is already a real directory and loads; nothing to do"
            return 0
        fi
        mns_broken_real=1
    elif native_sqlite3_present "$mns_path"; then
        echo "ERROR: unexpected sqlite3 destination type: $mns_path" >&2
        return 1
    fi
    if [ -z "$mns_source" ]; then
        mns_source="$NATIVE_SQLITE3_FIRMWARE_DIR"
    fi
    if [ ! -d "$mns_source" ] || [ -L "$mns_source" ]; then
        if [ -L "$mns_path" ] && [ "$mns_broken_real" = 0 ] && ! native_sqlite3_reinstall_impossible; then
            if ! rm -f "$mns_path" || native_sqlite3_present "$mns_path"; then
                echo 'ERROR: could not remove dangling sqlite3 symlink' >&2
                return 1
            fi
        fi
        native_sqlite3_unrepaired 'firmware source absent' "$mns_broken_real"
        return $?
    fi
    if [ -z "$NS_LOCKED" ] || [ "$(native_sqlite3_pkg_version "$mns_source")" != "$NS_LOCKED" ]; then
        native_sqlite3_unrepaired 'source pin missing or source version mismatch' "$mns_broken_real"
        return $?
    fi
    if ! native_sqlite3_dir_loads "$mns_source" 2>"$TMP_DIR/sqlite3-source-load.err"; then
        echo "WARN: source sqlite3 does not open :memory: at $mns_source" >&2
        tail -5 "$TMP_DIR/sqlite3-source-load.err" >&2 || true
        native_sqlite3_unrepaired 'source load failed' "$mns_broken_real"
        return $?
    fi
    mns_need_kb="$(du -sk "$mns_source" 2>/dev/null | awk '{print $1}')"
    case "$mns_need_kb" in ''|*[!0-9]*) mns_need_kb=0 ;; esac
    mns_avail_kb="$(df -k "$mns_modules" 2>/dev/null | tail -1 | awk '{print $4}')"
    case "$mns_avail_kb" in ''|*[!0-9]*) mns_avail_kb=0 ;; esac
    if [ "$mns_avail_kb" -gt 0 ] && [ "$mns_avail_kb" -lt $((mns_need_kb + 51200)) ]; then
        echo "ERROR: $mns_modules has ${mns_avail_kb}K free; materialising sqlite3 needs ${mns_need_kb}K plus 50M of headroom" >&2
        return 1
    fi
    mkdir -p "$mns_modules" || return 1
    mns_stage="$(mktemp -d "$mns_modules/.osi-sqlite3-stage.XXXXXX" 2>/dev/null || true)"
    if [ -z "$mns_stage" ] || [ ! -d "$mns_stage" ] || [ -L "$mns_stage" ]; then
        echo 'ERROR: could not create sqlite3 stage' >&2
        return 1
    fi
    if ! cp -a "$mns_source/." "$mns_stage/"; then
        if ! rm -rf "$mns_stage" || native_sqlite3_present "$mns_stage"; then
            echo "ERROR: sqlite3 copy failed and stage cleanup may be partial: $mns_stage" >&2
        else
            echo 'ERROR: could not copy sqlite3 into stage' >&2
        fi
        return 1
    fi
    if ! native_sqlite3_dir_loads "$mns_stage" 2>"$TMP_DIR/sqlite3-stage-load.err"; then
        if ! rm -rf "$mns_stage" || native_sqlite3_present "$mns_stage"; then
            echo "ERROR: staged sqlite3 failed load and cleanup may be partial: $mns_stage" >&2
            return 1
        fi
        tail -5 "$TMP_DIR/sqlite3-stage-load.err" >&2 || true
        native_sqlite3_unrepaired 'staged copy load failed under installed peers' "$mns_broken_real"
        return $?
    fi
    mns_marker="$mns_stage/.osi-sqlite3-candidate-owner"
    if native_sqlite3_present "$mns_marker"; then
        echo "ERROR: copied sqlite3 stage already contains an ownership marker: $mns_marker" >&2
        return 1
    fi
    mns_backup="$(mktemp -d "$mns_modules/.osi-sqlite3-rollback.XXXXXX" 2>/dev/null || true)"
    if [ -z "$mns_backup" ] || [ ! -d "$mns_backup" ] || [ -L "$mns_backup" ]; then
        echo "ERROR: could not allocate sqlite3 rollback; stage retained at $mns_stage" >&2
        return 1
    fi
    if ! printf '%s\n' 'osi-sqlite3-deploy-v2' > "$mns_backup/.owner" ||
       ! native_sqlite3_new_exact_file "$mns_marker" "$mns_backup"; then
        echo "ERROR: sqlite3 ownership marker failed; inspect $mns_backup and $mns_stage" >&2
        return 1
    fi
    # Recovery reads .owner, the marker and the staged files after the renames
    # below. Without a flush, power loss can keep a committed rename while
    # those bytes are still unwritten on the SD card.
    if ! sync; then
        echo 'WARN: sync failed; the sqlite3 swap may not survive a power loss' >&2
    fi
    if native_sqlite3_present "$mns_path"; then
        if [ ! -d "$mns_path" ] && [ ! -L "$mns_path" ]; then
            echo "ERROR: unexpected sqlite3 destination before swap: $mns_path" >&2
            return 1
        fi
        if ! mv "$mns_path" "$mns_backup/original"; then
            echo "ERROR: old sqlite3 rename reported failure; inspect $mns_path, $mns_backup/original and $mns_stage" >&2
            native_sqlite3_report_paths "$mns_path" "$mns_backup/original" "$mns_stage" "$mns_backup/.owner"
            return 1
        fi
        if native_sqlite3_present "$mns_path" || ! native_sqlite3_present "$mns_backup/original"; then
            echo "ERROR: old sqlite3 rename left ambiguous state: $mns_backup" >&2
            return 1
        fi
    fi
    if native_sqlite3_present "$mns_path"; then
        echo "ERROR: sqlite3 destination appeared before promotion: $mns_path" >&2
        return 1
    fi
    if ! mv "$mns_stage" "$mns_path"; then
        echo "ERROR: sqlite3 stage rename reported failure; inspect $mns_stage, $mns_path and $mns_backup" >&2
        native_sqlite3_report_paths "$mns_stage" "$mns_path" "$mns_backup/original" "$mns_backup/.owner"
        return 1
    fi
    if native_sqlite3_present "$mns_stage" || ! native_sqlite3_owned_final "$mns_backup"; then
        echo "ERROR: sqlite3 promotion left ambiguous state: $mns_backup" >&2
        return 1
    fi
    if [ "$(native_sqlite3_pkg_version "$mns_path")" != "$NS_LOCKED" ] ||
       ! native_sqlite3_dir_loads "$mns_path" >/dev/null 2>&1; then
        echo "ERROR: promoted sqlite3 failed final pin/load; rollback retained at $mns_backup" >&2
        native_sqlite3_rollback_failed_final "$mns_backup"
        return 1
    fi
    if ! native_sqlite3_remove_backup "$mns_backup"; then
        echo "ERROR: verified sqlite3 installed but rollback cleanup may be partial: $mns_backup" >&2
        return 1
    fi
    if ! rm -f "$mns_path/.osi-sqlite3-candidate-owner"; then
        echo "ERROR: verified sqlite3 installed but orphan marker removal failed: $mns_path" >&2
        return 1
    fi
    mns_owner="$(ls -ld "$mns_modules" 2>/dev/null | awk '{print $3 ":" $4}')"
    case "$mns_owner" in ''|:*|*:) ;; *) chown -R "$mns_owner" "$mns_path" 2>/dev/null || true ;; esac
    echo "OK: materialised $mns_path from $mns_source (${mns_need_kb}K); npm now leaves the native module alone"
    return 0
}

verify_native_sqlite3_after_npm() {
    echo "--- Native sqlite3 verification ---"
    if ( cd "$NODE_RED_ROOT" && native_sqlite3_dir_loads sqlite3 ); then
        echo "OK: require('sqlite3') resolves in $NODE_RED_ROOT and opens :memory:"
        return 0
    fi
    echo "ERROR: require('sqlite3') failed in $NODE_RED_ROOT after npm install." >&2
    echo "ERROR: Node-RED cannot open the edge database without it; stopping before the schema migration." >&2
    return 1
}

ensure_sqlite3_cli() {
    if command -v sqlite3 >/dev/null 2>&1; then
        return 0
    fi
    if command -v opkg >/dev/null 2>&1; then
        echo "sqlite3 CLI absent; installing sqlite3-cli via opkg"
        opkg update >/dev/null 2>&1 || true
        opkg install sqlite3-cli >/dev/null 2>&1 || true
    fi
    if command -v sqlite3 >/dev/null 2>&1; then
        return 0
    fi
    echo "ERROR: sqlite3 CLI unavailable and could not be installed; refusing schema migration" >&2
    return 1
}

seed_db_if_missing() {
    echo "--- farming.db ---"
    if [ -e "$DB_PATH.osi-recovery" ] || [ -L "$DB_PATH.osi-recovery" ]; then
        if [ ! -f "$DB_PATH" ] || ! check_live_db_readonly; then
            echo "HELD: Database recovery is incomplete. Refusing to seed $DB_PATH." >&2
            return 1
        fi
    fi
    if [ -e "$DB_PATH.legacy-device-fk-repair.lock" ] || [ -L "$DB_PATH.legacy-device-fk-repair.lock" ]; then
        echo "ERROR: incomplete legacy device FK repair; inspect its receipt using .claude/skills/osi-live-ops-runbook/references/repair.md#legacy-device-foreign-key-repair before seeding." >&2
        return 1
    fi
    if [ -e "$DB_PATH.legacy-device-fk-writer-hold" ] || [ -L "$DB_PATH.legacy-device-fk-writer-hold" ]; then
        echo "ERROR: missing database with a durable writer hold; preserve recovery evidence before seeding." >&2
        return 1
    fi
    if [ -e "$DB_PATH" ]; then
        echo "SKIP: existing live database preserved at $DB_PATH"
        return 0
    fi
    if [ -e "$DB_PATH-wal" ] || [ -L "$DB_PATH-wal" ] || [ -e "$DB_PATH-shm" ] || [ -L "$DB_PATH-shm" ] || [ -e "$DB_PATH-journal" ] || [ -L "$DB_PATH-journal" ]; then
        echo "ERROR: $DB_PATH is missing but SQLite sidecar files exist." >&2
        echo "Refusing to seed; inspect $DB_DIR before continuing." >&2
        return 1
    fi

    if ! ensure_sqlite3_cli; then
        echo "ERROR: cannot validate a fresh database seed without the sqlite3 CLI; no seed was published" >&2
        return 1
    fi

    local seed_tmp check
    mkdir -p "$DB_DIR" || return 1
    seed_tmp="$(mktemp "$DB_PATH.osi-stage.XXXXXX")" || return 1
    if ! fetch "$SEED_DB_REL" "$seed_tmp"; then
        rm -f "$seed_tmp"
        echo "ERROR: could not fetch $SEED_DB_REL" >&2
        return 1
    fi
    if ! check="$(sqlite3 -batch -bail -readonly "$seed_tmp" 'PRAGMA integrity_check;')" ||
        [ "$check" != ok ] || [ ! -s "$seed_tmp" ]; then
        rm -f "$seed_tmp"
        echo "ERROR: downloaded database seed failed integrity_check" >&2
        return 1
    fi
    if ! node - "$seed_tmp" "$DB_PATH" <<'NODE'
  const fs = require('node:fs');
  const path = require('node:path');
  const [stage, target] = process.argv.slice(2);
  const fd = fs.openSync(stage, 'r');
  try {
    fs.fchmodSync(fd, 0o644);
    fs.fsyncSync(fd);
  } finally {
    fs.closeSync(fd);
  }
  const dir = fs.openSync(path.dirname(target), 'r');
  try {
    for (const suffix of ['.osi-recovery', '.legacy-device-fk-repair.lock', '.legacy-device-fk-writer-hold', '-wal', '-shm', '-journal']) {
      if (fs.lstatSync(target + suffix, { throwIfNoEntry: false })) {
        throw new Error('database recovery record or sidecar appeared before seeding: ' + suffix);
      }
    }
    let published = false;
    try {
      fs.linkSync(stage, target);
      published = true;
    } catch (error) {
      if (error.code !== 'EEXIST' || !fs.lstatSync(target).isFile()) throw error;
    }
    if (published) {
      try {
        fs.fsyncSync(dir);
      } catch (error) {
        fs.unlinkSync(target);
        fs.fsyncSync(dir);
        throw error;
      }
      console.log('OK: seeded new database at ' + target);
    } else {
      console.log('SKIP: a live database appeared during deploy and was preserved');
    }
  } finally {
    fs.closeSync(dir);
  }
NODE
    then
        rm -f "$seed_tmp"
        echo "ERROR: could not publish database seed" >&2
        return 1
    fi
    rm -f "$seed_tmp" || return 1
}

node_red_restart_needed=0

# identityd deploy lifecycle begin
IDENTITYD_LOCK_PATH="/var/run/osi-identityd.lock"
identityd_deploy_state="untouched"

recovery_hold_present() {
    for recovery_suffix in .osi-recovery .legacy-device-fk-repair.lock .legacy-device-fk-writer-hold; do
        if [ -e "$DB_PATH$recovery_suffix" ] || [ -L "$DB_PATH$recovery_suffix" ]; then return 0; fi
    done
    return 1
}

repair_health_start() {
    if recovery_hold_present; then
        # Both this gate and the installed init validate the current pair.
        # An old but schema-compatible payload must never restart under hold.
        node /usr/share/node-red/osi-db-integrity/index.js --repair-health-check "$DB_PATH" "${SWAP_ROOT:-/srv/node-red}/flows.json" || return 1
        HELD_HEALTH_STARTED=1
        OSI_LEGACY_REPAIR_HEALTH=1 "${NODE_RED_INIT:-/etc/init.d/node-red}" "$@"
    else
        "${NODE_RED_INIT:-/etc/init.d/node-red}" "$@"
    fi
}

identityd_service() {
    case "$1" in
        enable|start|restart)
            if recovery_hold_present; then
                echo "HELD: identityd enable/start deferred until scripts/repair-legacy-device-fk.js --release-hold" >&2
                return 1
            fi
            ;;
    esac
    /etc/init.d/osi-identityd "$@"
}

identityd_sleep() {
    sleep "$1"
}

identityd_lock_present() {
    [ -e "$IDENTITYD_LOCK_PATH" ] || [ -L "$IDENTITYD_LOCK_PATH" ]
}

wait_for_identityd_quiescence() {
    identityd_quiesce_attempts=0
    while identityd_service running || identityd_lock_present; do
        identityd_quiesce_attempts=$((identityd_quiesce_attempts + 1))
        [ "$identityd_quiesce_attempts" -lt 10 ] || return 1
        identityd_sleep 1
    done
}

wait_for_identityd_ready() {
    identityd_ready_attempts=0
    while ! identityd_service ready; do
        identityd_ready_attempts=$((identityd_ready_attempts + 1))
        [ "$identityd_ready_attempts" -lt 5 ] || return 1
        identityd_sleep 1
    done
}

quiesce_identityd_instance() {
    if identityd_service running || identityd_lock_present; then
        identityd_service stop || true
    fi
    wait_for_identityd_quiescence
}

quiesce_identityd_for_deploy() {
    echo "--- Quiesce gateway identity supervisor before schema migration ---"
    if identityd_service running; then
        identityd_deploy_state="restore_running"
    else
        identityd_deploy_state="restore_stopped"
    fi
    if ! quiesce_identityd_instance; then
        echo "ERROR: identityd did not release procd state and $IDENTITYD_LOCK_PATH; refusing schema migration" >&2
        return 1
    fi
    echo "OK"
}

hold_identityd_stopped() {
    DEPLOY_IDENTITYD_STATE=unknown
    echo "ERROR: migrated database has no proven compatible active payload; keeping identityd stopped" >&2
    if ! quiesce_identityd_instance; then
        echo "ERROR: could not prove identityd stopped after the committed migration" >&2
        DEPLOY_RECOVERY_INCOMPLETE=1
        return 1
    fi
    identityd_deploy_state="fatal_hold"
    DEPLOY_IDENTITYD_STATE=stopped
    return 0
}

restore_identityd_prior_state() {
    if recovery_hold_present; then
        quiesce_identityd_instance || return 1
        return 0
    fi
    case "$identityd_deploy_state" in
        untouched|disarmed|fatal_hold)
            return 0
            ;;
        restore_running|restore_stopped)
            ;;
        *)
            echo "ERROR: unknown identityd deploy state: $identityd_deploy_state" >&2
            return 1
            ;;
    esac

    DEPLOY_IDENTITYD_STATE=unknown
    echo "--- Restore gateway identity supervisor after interrupted deploy ---"
    if ! quiesce_identityd_instance; then
        echo "ERROR: could not quiesce a partial identityd activation" >&2
        return 1
    fi
    if [ "$identityd_deploy_state" = "restore_stopped" ]; then
        identityd_deploy_state="disarmed"
        DEPLOY_IDENTITYD_STATE=stopped
        echo "OK: identityd restored to stopped state"
        return 0
    fi

    identityd_service start
    if ! wait_for_identityd_ready; then
        echo "ERROR: identityd did not become ready while restoring prior state" >&2
        quiesce_identityd_instance || true
        return 1
    fi
    identityd_deploy_state="disarmed"
    DEPLOY_IDENTITYD_STATE=running
    echo "OK"
}

# A deploy that migrated the database and cannot return to a payload proven
# to fit it holds Node-RED stopped (DD10). The operator gets one line, as the
# deploy's last output and in /srv/node-red/DEPLOY-HELD: the state, the
# payload that failed, and what to do in order. The retry of the deploy comes
# first: it checks the payload again and keeps every change written since the
# migration. Restoring the pre-migration backup is the last resort, and the
# line says what it loses. A committed deploy removes the file.
DEPLOY_HELD_FILE="${SWAP_ROOT:-/srv/node-red}/DEPLOY-HELD"
record_deploy_hold() {
    DEPLOY_OUTCOME_HOLD=1
    rdh_db="${DB_PATH:-/data/db/farming.db}"
    rdh_root="${SWAP_ROOT:-/srv/node-red}"
    rdh_backup_dir="${backup_dir:-${MIGRATE_BACKUP_DIR:-/data/backups/migrate}}"
    rdh_backup="$(ls -1t "$rdh_backup_dir"/"$(basename "$rdh_db")".premigrate-* 2>/dev/null | head -n 1)"
    if [ -n "$rdh_backup" ]; then
        rdh_taken="taken ${rdh_backup##*.premigrate-}"
    else
        rdh_backup="<newest $rdh_backup_dir/$(basename "$rdh_db").premigrate-*>"
        rdh_taken="taken before the migration"
    fi
    rdh_prev="${PREV_STAMP:-?}"
    rdh_line="HELD: Node-RED stopped. payloads/${DEPLOY_STAMP:-?} failed after migrating $rdh_db, and payloads/$rdh_prev does not fit the new schema. State: held (${rdh_root}/payload-state.json); the database and payloads/${DEPLOY_STAMP:-?} are kept as they are. First: run the deploy again, the same way; it checks payloads/${DEPLOY_STAMP:-?} again and keeps all data. Last resort, only when the retry cannot bring the gateway up: the backup $rdh_backup ($rdh_taken) loses everything written to the database since it was taken; nothing more is lost while the gateway stays held, since Node-RED is stopped. The command puts back the release version recorded with payloads/$rdh_prev (left as it is when none was recorded) and leaves the copies $rdh_backup and $rdh_db.bak-* on disk, each about the size of the database: remove them once the gateway runs well. Restore it and return to payloads/$rdh_prev with: cp '$rdh_backup' '$rdh_db.restore' && mv '$rdh_db.restore' '$rdh_db' && rm -f '$rdh_db-wal' '$rdh_db-shm' && node -e \"const s=require('$rdh_root/.payload-swap.js'); s.flipTo('$rdh_root','$rdh_prev','${GUI_ROOT:-/usr/lib/node-red/gui}'); s.writePayloadState('$rdh_root','$rdh_prev','healthy','restored from the pre-migration backup by the operator','operator')\" && { v=\"\$(cat '$rdh_root/payloads/$rdh_prev/release-version' 2>/dev/null)\"; [ -z \"\$v\" ] || { uci set osi-server.cloud.firmware_version=\"\$v\" && uci commit osi-server; }; } && rm -f '$rdh_root/DEPLOY-HELD' && /etc/init.d/osi-identityd start && ${NODE_RED_INIT:-/etc/init.d/node-red} start"
    printf '%s\n' "$rdh_line" > "${DEPLOY_HELD_FILE:-$rdh_root/DEPLOY-HELD}" 2>/dev/null || true
    printf '%s\n' "$rdh_line" >&2
}

# node-red start check begin
# Judges one start of Node-RED from what can be observed. The log lines of
# the start are the lines after a marker this deploy writes with logger just
# before the start, never lines counted by position in logread's ring: a
# full ring evicts, and the count then points past the start.
#
# A hold or a rollback needs an observed failure: one of the start error
# lines below in the start's lines, the service not running, or /gui not
# answering within its time. The completion line merely not seen (the
# marker in no log this gateway keeps) with the service running and /gui
# answering is "unverified": the payload stays active and running, and the
# next deploy owes its check. Unchecked is not failed.
#
# The error lines: the boot node's own "devices rebuild ABORTED", and three
# lines Node-RED 4.0.9 and 3.1.15 print when a start fails ("Uncaught
# Exception:", "Failed to start server:", "Error loading flows:"; read from
# their red.js and runtime locale).
NODE_RED_START_FAILURE_LINES='devices rebuild ABORTED|Uncaught Exception:|Failed to start server:|Error loading flows:'
node_red_log_marks=0

# limited call begin
# logread and ubus can wait for ever for an answer, and the gateways have no
# timeout(1). The ubus limit is above ubus's own 30 s for a call, so only a
# call that ubus itself would not end is cut.
NODE_RED_LOG_LIMIT=10
NODE_RED_STATE_LIMIT=40

# Runs a command for at most $1 seconds; returns 137 when it was cut. The
# command's stderr is dropped. Nothing started here outlives the call: the
# watcher ends its own sleep when it is told to stop. Should the calling
# shell alone be killed, the watcher still ends the command at the limit.
run_limited() (
    rl_secs="$1"
    shift
    "$@" &
    rl_pid=$!
    (
        # Until the sleep starts, $! is still the command.
        trap '
            trap "" TERM
            [ -z "$!" ] || [ "$!" = "$rl_pid" ] || kill -9 "$!" || true
            wait || true
            exit 0
        ' TERM
        sleep "$rl_secs" &
        wait "$!" || true
        trap - TERM
        kill -9 "$rl_pid" || true
    ) >/dev/null &
    rl_watch=$!
    trap '
        trap "" HUP INT TERM
        kill -9 "$rl_pid" || true
        kill "$rl_watch" || true
        wait || true
        exit 1
    ' HUP INT TERM
    rl_rc=0
    wait "$rl_pid" || rl_rc=$?
    kill "$rl_watch" || true
    wait "$rl_watch" || true
    exit "$rl_rc"
) 2>/dev/null
# limited call end

# Writes a marker unique to the start that follows it.
mark_node_red_log() {
    node_red_log_marks=$((node_red_log_marks + 1))
    NODE_RED_LOG_MARK="osi-deploy: Node-RED start ${DEPLOY_STAMP:-?}.$$.$node_red_log_marks follows"
    logger -t osi-deploy "$NODE_RED_LOG_MARK" 2>/dev/null || true
}

# Judges the log lines after the last marker m, on stdin or, given a file, in
# <file>.old and then <file>. Prints one line: "failed: " and the first error
# line (at most 500 characters), else "complete" or "started"; nothing without
# the marker. Only a short error excerpt is returned.
#
# The log service renames <file> to <file>.old and starts a new <file>. <file> is
# opened first, so a rename in between repeats lines and never skips any. After
# a read error a completion does not count: a failure may be in what is missing.
#
# The error lines are part of the program text: BusyBox awk compiles a pattern
# held in a variable again for every line, which makes two full files take 14 s
# instead of 2 s on emulated ARM, past the limit.
NODE_RED_LOG_SUMMARY='
function look(l) {
    if (index(l, m)) { seen = 1; gap = 0; done = 0; bad = "" }
    else if (!seen) return
    else if (bad == "" && l ~ /'"$NODE_RED_START_FAILURE_LINES"'/) bad = substr(l, 1, 500)
    else if (index(l, "sync-init: schema init complete")) done = 1
}
BEGIN {
    if (ARGC > 1) {
        file = ARGV[1]
        ARGV[1] = "/dev/null"
        more = (getline first < file)
        open_failed = (more < 0)
        while ((old = (getline line < (file ".old"))) > 0) look(line)
        if (old < 0) gap = 1
        if (more > 0) look(first)
        while (more > 0 && (more = (getline line < file)) > 0) look(line)
        if (more < 0) gap = 1
    }
}
{ look($0) }
END {
    if (bad != "") print "failed: " bad
    else if (done && open_failed && old == 0) print "check-current"
    else if (seen && gap) print "incomplete"
    else if (done) print "complete"
    else if (seen) print "started"
}'

# One look at the log of the start: first the persistent log UCI names, if any,
# then logread where that log leaves the start open. Its writer can lag or stop,
# so each look reads it again. While the persistent log shows the marker it is
# the only source, except in the last look. $1 says when else logread is asked:
#   wait  not while the persistent log can be read
#   due   when the persistent log does not show the marker
#   last  when the persistent log shows neither completion nor a failure
# Without a persistent log, or when it cannot be read, every look asks logread.
# Sets
#   nrl_found   what NODE_RED_LOG_SUMMARY printed
#   nrl_from    " in <file>" when that came from the persistent log
#   nrl_unseen  why the log could not be judged to its end, or nothing
#   nrl_cut     the seconds spent in calls that were cut
#   nrl_asked   1 when logread was asked, else 0
look_at_node_red_log() {
    nrl_found=""
    nrl_from=""
    nrl_unseen="the start's marker is not in the log (evicted or not logged)"
    nrl_cut=0
    nrl_asked=0
    [ -n "${NODE_RED_LOG_MARK:-}" ] || return 0

    nrl_not_in_file=""
    nrl_readable=0
    nrl_rc=0
    nrl_file="$(run_limited "$NODE_RED_LOG_LIMIT" uci -q get 'system.@system[0].log_file')" || nrl_rc=$?
    if [ "$nrl_rc" = 137 ]; then
        nrl_cut="$NODE_RED_LOG_LIMIT"
        nrl_not_in_file=", nor could the log file setting be read within ${NODE_RED_LOG_LIMIT}s"
    elif [ "$nrl_rc" = 0 ] && [ -n "$nrl_file" ]; then
        nrl_found="$(run_limited "$NODE_RED_LOG_LIMIT" awk -v m="$NODE_RED_LOG_MARK" "$NODE_RED_LOG_SUMMARY" "$nrl_file")" || nrl_rc=$?
        # Between rename and open(O_CREAT), .old is the entire log. If the
        # current log exists but could not be read, it could hide a failure.
        if [ "$nrl_found" = check-current ]; then
            if [ -e "$nrl_file" ] || [ -L "$nrl_file" ]; then
                nrl_found=incomplete
            else
                nrl_found=complete
                nrl_file="$nrl_file.old"
            fi
        fi
        if [ -n "$nrl_found" ]; then
            nrl_from=" in $nrl_file"
            nrl_unseen=""
        elif [ "$nrl_rc" = 137 ]; then
            nrl_cut="$NODE_RED_LOG_LIMIT"
            nrl_not_in_file=", nor could $nrl_file be read within ${NODE_RED_LOG_LIMIT}s"
        else
            nrl_not_in_file=", nor in $nrl_file"
            if [ -f "$nrl_file" ] && [ -r "$nrl_file" ]; then
                nrl_readable=1
            fi
        fi
    fi
    case "$nrl_found" in
        failed:*|complete) return 0 ;;
        started) [ "$1" = last ] || return 0 ;;
        '') [ "$1" != wait ] || [ "$nrl_readable" = 0 ] || return 0 ;;
    esac

    if ! command -v logread >/dev/null 2>&1; then
        [ -n "$nrl_found" ] || nrl_unseen="logread is unavailable$nrl_not_in_file"
        return 0
    fi
    nrl_asked=1
    # What logread printed before it was cut still counts.
    nrl_ring="$({
        { run_limited "$NODE_RED_LOG_LIMIT" logread || [ "$?" != 137 ] || printf 'cut ' >&3; } \
            | awk -v m="$NODE_RED_LOG_MARK" "$NODE_RED_LOG_SUMMARY"
    } 3>&1)" || true
    nrl_ring_unseen=""
    case "$nrl_ring" in
        'cut '*)
            nrl_ring="${nrl_ring#cut }"
            nrl_cut=$((nrl_cut + NODE_RED_LOG_LIMIT))
            nrl_ring_unseen="logread did not finish within ${NODE_RED_LOG_LIMIT}s"
            ;;
        '') nrl_ring_unseen="$nrl_unseen" ;;
    esac
    case "$nrl_ring" in
        failed:*|complete)
            nrl_found="$nrl_ring"
            nrl_from=""
            nrl_unseen=""
            ;;
        *)
            # logread settles nothing: what the persistent log showed stands.
            if [ -z "$nrl_found" ]; then
                nrl_found="$nrl_ring"
                nrl_unseen="$nrl_ring_unseen"
                [ -n "$nrl_ring" ] || nrl_unseen="$nrl_unseen$nrl_not_in_file"
            fi
            ;;
    esac
    return 0
}

# Waits for /gui alone (the service state could not be read).
wait_for_gui() {
    gui_elapsed=0
    while [ "$gui_elapsed" -lt "$1" ]; do
        if wget -q -O /dev/null --spider "http://127.0.0.1:1880/gui" 2>/dev/null; then
            return 0
        fi
        sleep 1
        gui_elapsed=$((gui_elapsed + 1))
    done
    return 1
}

# Linux uptime is monotonic across wall-clock corrections. Keep counting
# sleeps and cut calls if procfs is unavailable.
node_red_uptime() {
    if read -r nrs_now nrs_idle 2>/dev/null < /proc/uptime; then
        nrs_now=${nrs_now%%.*}
    else
        nrs_now=""
    fi
}

# Sets NODE_RED_START_VERDICT (healthy, unverified or failed) and
# NODE_RED_START_REASON for the start after the last marker.
# $1: seconds to wait for the completion line; $2: seconds for /gui. A call
# that was cut counts with its limit; /gui is asked at least once.
#
# A persistent log that can be read but does not show the marker gets 20 s to
# catch up. After that logread is asked too, at most once every 30 s during the
# wait. The last look is outside that count: it is the last chance to see a
# failure or the completion.
check_node_red_start() {
    nrs_init_timeout="$1"
    case "$nrs_init_timeout" in ''|*[!0-9]*|0) nrs_init_timeout=45 ;; esac
    nrs_health_timeout="$2"
    case "$nrs_health_timeout" in ''|*[!0-9]*|0) nrs_health_timeout=30 ;; esac
    nrs_complete=0
    nrs_elapsed=0
    nrs_seen=""
    nrs_logread_at=20
    node_red_uptime
    nrs_start=$nrs_now
    while [ "$nrs_elapsed" -lt "$nrs_init_timeout" ]; do
        if [ "$nrs_elapsed" -ge "$nrs_logread_at" ]; then
            look_at_node_red_log due
        else
            look_at_node_red_log wait
        fi
        nrs_elapsed=$((nrs_elapsed + nrl_cut))
        node_red_uptime
        if [ -n "$nrs_start" ] && [ -n "$nrs_now" ] && [ "$((nrs_now - nrs_start))" -gt "$nrs_elapsed" ]; then
            nrs_elapsed=$((nrs_now - nrs_start))
        fi
        [ "$nrl_asked" = 0 ] || nrs_logread_at=$((nrs_elapsed + 30))
        case "$nrl_found" in
            failed:*)
                NODE_RED_START_VERDICT=failed
                NODE_RED_START_REASON="the start logged: ${nrl_found#failed: }"
                return 0
                ;;
            complete)
                nrs_complete=1
                nrs_seen="after ${nrs_elapsed}s$nrl_from"
                break
                ;;
        esac
        [ "$nrs_elapsed" -lt "$nrs_init_timeout" ] || break
        sleep 2
        nrs_elapsed=$((nrs_elapsed + 2))
    done
    if wait_for_node_red_health "$nrs_health_timeout"; then
        nrs_health=ok
    else
        nrs_health_rc=$?
        nrs_health=failed
        if [ "$nrs_health_rc" = "2" ]; then
            # The service state could not be read: that is not an observed
            # failure. /gui decides.
            nrs_gui_timeout=$((nrs_health_timeout - ${probe_elapsed:-0} - ${probe_stalled:-0}))
            [ "$nrs_gui_timeout" -gt 0 ] || nrs_gui_timeout=1
            if wait_for_gui "$nrs_gui_timeout"; then
                nrs_health=unknown-state
            fi
        fi
    fi
    # One last look before the verdict: a failure line can follow the
    # completion line or /gui's answer, and the completion line can come
    # after its wait ended. The persistent log may have stopped at the marker,
    # so this look asks logread unless that log shows completion or a failure.
    look_at_node_red_log last
    if [ "$nrs_complete" != 1 ] && [ "$nrl_found" = complete ]; then
        nrs_complete=1
        nrs_seen="after its ${nrs_init_timeout}s wait$nrl_from"
    fi
    if [ "$nrl_found" != "${nrl_found#failed: }" ]; then
        NODE_RED_START_VERDICT=failed
        NODE_RED_START_REASON="the start logged: ${nrl_found#failed: }"
    elif [ "$nrs_health" = failed ]; then
        NODE_RED_START_VERDICT=failed
        case "${node_red_state:-}" in
            running) NODE_RED_START_REASON="the service is running but /gui did not answer within ${nrs_health_timeout}s" ;;
            stopped) NODE_RED_START_REASON="the service is not running after ${nrs_health_timeout}s" ;;
            *) NODE_RED_START_REASON="/gui did not answer within ${nrs_health_timeout}s" ;;
        esac
    elif [ "$nrs_complete" = 1 ] && [ "$nrs_health" = ok ]; then
        NODE_RED_START_VERDICT=healthy
        NODE_RED_START_REASON="the boot node logged 'sync-init: schema init complete' $nrs_seen; the service is running and /gui answers"
    else
        NODE_RED_START_VERDICT=unverified
        if [ "$nrs_complete" != 1 ]; then
            if [ "$nrl_found" = incomplete ]; then
                NODE_RED_START_REASON="could not read $nrl_file to the end, so the start could not be verified"
            elif [ -n "$nrl_unseen" ]; then
                NODE_RED_START_REASON="$nrl_unseen, so the completion line could not be seen"
            else
                NODE_RED_START_REASON="the completion line was not seen within ${nrs_init_timeout}s$nrl_from"
            fi
        else
            NODE_RED_START_REASON="the service state could not be read"
        fi
        NODE_RED_START_REASON="$NODE_RED_START_REASON; /gui answers and no failure was observed"
    fi
    return 0
}
# node-red start check end

# The health check a deploy owed when it was cut between its switch and its
# check: restart Node-RED on the active payload and judge that start as the
# deploy's own check does. Returns non-zero only on an observed failure;
# NODE_RED_START_VERDICT says healthy or unverified otherwise.
run_owed_health_check() {
    swap_call writePayloadState "${owed_payload:-}" unverified "its owed health check is running" deploy.sh >/dev/null || true
    mark_node_red_log
    if ! repair_health_start restart; then
        NODE_RED_START_VERDICT=failed
        NODE_RED_START_REASON="the Node-RED restart failed"
        return 1
    fi
    check_node_red_start "${NODE_RED_INIT_TIMEOUT:-45}" "${NODE_RED_HEALTH_TIMEOUT:-30}"
    if recovery_hold_present; then
        hold_node_red_stopped || return 1
        HELD_HEALTH_STARTED=0
    fi
    [ "$NODE_RED_START_VERDICT" != failed ]
}

# A deploy refused after it stopped Node-RED, without having changed the
# database or the active payload, leaves the gateway as it found it: the
# payload that ran before runs again (it may be recorded for another schema:
# it ran on this one seconds ago). A gateway this deploy found stopped, held
# for example, stays stopped and keeps its state. Returns non-zero when the
# database or the active payload changed since the stop.
restore_as_found() {
    [ -n "${PRE_STOP_SCHEMA:-}" ] || return 1
    raf_schema="$(schema_compatibility_metadata 2>/dev/null || true)"
    raf_active="$(swap_call currentStamp 2>/dev/null || true)"
    # A ledger numbering reconciliation cut part way (#759) has either not
    # committed (the schema as found), or committed exactly the ledger it
    # announced: ledger rows only, nothing the old payload reads.
    if [ -n "$raf_schema" ] && [ "$raf_schema" != "$PRE_STOP_SCHEMA" ] \
        && [ -n "${RECONCILE_PLANNED_SCHEMA:-}" ] && [ -f "$RECONCILE_PLANNED_SCHEMA" ] \
        && [ "$raf_schema" = "$(cat "$RECONCILE_PLANNED_SCHEMA" 2>/dev/null)" ]; then
        echo "NOTE: the ledger numbering reconciliation renumbered ledger rows only; the schema the previous payload ran on is unchanged" >&2
        PRE_STOP_SCHEMA="$raf_schema"
    fi
    if [ "$raf_schema" != "$PRE_STOP_SCHEMA" ] || [ "$raf_active" != "${PRE_STOP_ACTIVE:-}" ]; then
        return 1
    fi
    # A ledger that still reads proves nothing about the pages behind it (a
    # file cut while it was being copied back, #762): check them first.
    if [ "$(sqlite3 -readonly "$DB_PATH" 'PRAGMA quick_check' 2>/dev/null)" != ok ]; then
        echo "ERROR: the database fails PRAGMA quick_check; not returning to the payload as found" >&2
        return 1
    fi
    if [ "${PRE_STOP_RUNNING:-0}" != "1" ]; then
        echo "OK: Node-RED was not running when this deploy began; left as found (payloads/$raf_active)" >&2
        node_red_restart_needed=0
        return 0
    fi
    if [ -n "${DEPLOY_STAMP:-}" ] && [ "$DEPLOY_STAMP" != "$raf_active" ]; then
        swap_call discardPayload "$DEPLOY_STAMP" as-found >/dev/null 2>&1 || return 1
    fi
    if ! repair_health_start restart || ! wait_for_node_red_health "${NODE_RED_HEALTH_TIMEOUT:-30}"; then
        echo "ERROR: Node-RED did not come back on payloads/$raf_active as found" >&2
        return 1
    fi
    node_red_restart_needed=0
    DEPLOY_SERVICE_STATE=running
    echo "OK: the deploy was refused; payloads/$raf_active runs again as this deploy found it" >&2
    return 0
}

deploy_exit_handler() {
    exit_status="$1"
    trap - EXIT INT TERM HUP
    set +e
    if recovery_hold_present; then
        # The bundle receipt reports this recovery hold like any other hold:
        # `hold` only when both stops are proven here.
        hold_node_red_stopped || echo "ERROR: could not prove Node-RED stopped under the recovery hold" >&2
        DEPLOY_IDENTITYD_STATE=unknown
        if quiesce_identityd_instance; then
            DEPLOY_IDENTITYD_STATE=stopped
        else
            DEPLOY_RECOVERY_INCOMPLETE=1
            echo "ERROR: could not prove identityd stopped under the recovery hold" >&2
        fi
        # These are cleanup's held-writer proofs; the receipt below carries
        # them, so cleanup must not repeat them after it.
        HELD_HEALTH_STARTED=0
        identityd_deploy_state="fatal_hold"
        if [ -n "${DEPLOY_OUTCOME_FILE:-}" ] && ! write_deploy_outcome "$exit_status"; then
            echo "ERROR: could not persist deploy outcome" >&2
            exit_status=1
        fi
        cleanup
        exit "$exit_status"
    fi
    if [ "${ROLLBACK_RESTORED:-0}" = "1" ] && [ "$exit_status" -ne 0 ]; then
        echo "OK: preserving the verified rollback pair while returning deploy failure" >&2
        if ! restore_identityd_prior_state; then
            DEPLOY_IDENTITYD_RECOVERY_INCOMPLETE=1
            DEPLOY_IDENTITYD_STATE=unknown
            echo "ERROR: identityd could not be restored after the verified rollback" >&2
        fi
    elif [ "${DB_MIGRATION_COMMITTED:-0}" = "1" ] && [ "$exit_status" -ne 0 ]; then
        if [ -z "${PREV_STAMP:-}" ] && [ -n "${DEPLOY_STAMP:-}" ] && \
            { [ "${PAYLOAD_FLIPPED:-0}" = "1" ] || [ "${node_red_restart_needed:-0}" = "1" ]; }; then
            cleanup_failed_first_payload
            DEPLOY_HOLD_SERVICES=1
            if ! hold_identityd_stopped; then DEPLOY_RECOVERY_INCOMPLETE=1; DEPLOY_IDENTITYD_STATE=unknown; fi
        elif restart_previous_payload; then
            :
        else
            echo "ERROR: migrated database has no proven compatible active payload; keeping Node-RED stopped" >&2
            # The state goes first: node-red.init reads only the state file,
            # so a cut during the steps below still leaves a hold.
            swap_call writePayloadState "${DEPLOY_STAMP:-}" held "it failed after migrating the database and no payload that passed its health check fits it; see ${SWAP_ROOT:-/srv/node-red}/DEPLOY-HELD" deploy.sh >/dev/null 2>&1 || true
            DEPLOY_HOLD_SERVICES=1
            if ! hold_node_red_stopped; then DEPLOY_RECOVERY_INCOMPLETE=1; DEPLOY_SERVICE_STATE=unknown; fi
            if [ -n "${DEPLOY_STAMP:-}" ] && [ "${PAYLOAD_FLIPPED:-0}" != "1" ]; then
                swap_call discardPayload "$DEPLOY_STAMP" >/dev/null 2>&1 || true
            fi
            if ! hold_identityd_stopped; then DEPLOY_RECOVERY_INCOMPLETE=1; DEPLOY_IDENTITYD_STATE=unknown; fi
            record_deploy_hold
            if [ "${PAYLOAD_FLIPPED:-0}" = "1" ]; then
                swap_call markFailed "${DEPLOY_STAMP:-}" "its deploy failed after migrating the database" >/dev/null 2>&1 || true
            fi
        fi
    elif [ "$exit_status" -ne 0 ] && [ -z "${PREV_STAMP:-}" ] && [ -n "${DEPLOY_STAMP:-}" ] && \
        { [ "${PAYLOAD_FLIPPED:-0}" = "1" ] || [ "${node_red_restart_needed:-0}" = "1" ]; }; then
        cleanup_failed_first_payload
    else
        # A pre-activation failure still has the old pair live. Let the init
        # check see the pending attempt before recording its refusal.
        restored_as_found=0
        if [ "${node_red_restart_needed:-0}" = "1" ] && [ -n "${PREV_STAMP:-}" ] && restore_as_found; then
            restored_as_found=1
        fi
        if [ "${PAYLOAD_FLIPPED:-0}" != "1" ] && [ -n "${DEPLOY_STAMP:-}" ]; then
            swap_call discardPayload "$DEPLOY_STAMP" >/dev/null 2>&1 || true
        fi
        if [ "$restored_as_found" = "1" ]; then
            :
        elif [ "${node_red_restart_needed:-0}" = "1" ] && [ -n "${PREV_STAMP:-}" ] && \
            ! restart_previous_payload; then
            echo "ERROR: fallback payload is not proven compatible with the current database; keeping services stopped. Run the deploy again, the same way." >&2
            # Never stopped with nothing written: the state goes first.
            swap_call writePayloadState "$(swap_call currentStamp 2>/dev/null || true)" held "this deploy was refused after it stopped Node-RED, and no payload is proven to fit the database as the deploy left it; run the deploy again" deploy.sh >/dev/null 2>&1 || true
            DEPLOY_HOLD_SERVICES=1
            if ! hold_node_red_stopped; then DEPLOY_RECOVERY_INCOMPLETE=1; DEPLOY_SERVICE_STATE=unknown; fi
            if ! hold_identityd_stopped; then DEPLOY_RECOVERY_INCOMPLETE=1; DEPLOY_IDENTITYD_STATE=unknown; fi
        elif [ "${node_red_restart_needed:-0}" = "1" ] && [ -n "${PREV_STAMP:-}" ]; then
            :
        elif ! restart_node_red; then
            [ "$exit_status" -ne 0 ] || exit_status=1
        fi
    fi
    if [ "${DEPLOY_HOLD_SERVICES:-0}" != "1" ] && ! restore_identityd_prior_state; then
        DEPLOY_IDENTITYD_RECOVERY_INCOMPLETE=1
        DEPLOY_IDENTITYD_STATE=unknown
        [ "$exit_status" -ne 0 ] || exit_status=1
    elif [ "${DEPLOY_HOLD_SERVICES:-0}" != "1" ]; then
        DEPLOY_IDENTITYD_RECOVERY_INCOMPLETE=0
    fi
    # The copy of the previous command-ledger files is kept until a deploy
    # succeeds; a failed one leaves it for the operator.
    if [ "$exit_status" -eq 0 ]; then
        rm -rf "${NODE_RED_ROOT:-/srv/node-red}"/.osi-command-ledger-previous.*
    fi
    if [ -n "${DEPLOY_OUTCOME_FILE:-}" ] && ! write_deploy_outcome "$exit_status"; then
        echo "ERROR: could not persist deploy outcome" >&2
        exit_status=1
    fi
    cleanup
    exit "$exit_status"
}

install_deploy_exit_trap() {
    trap 'deploy_exit_handler $?' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    trap 'exit 129' HUP
}
# identityd deploy lifecycle end

restart_node_red() {
    if [ "$node_red_restart_needed" != "1" ]; then
        return 0
    fi
    DEPLOY_SERVICE_STATE=unknown
    echo "--- Restart Node-RED after schema migration ---"
    if repair_health_start start; then
        node_red_restart_needed=0
        echo "OK"
        return 0
    fi
    DEPLOY_RECOVERY_INCOMPLETE=1
    echo "ERROR: Node-RED did not start after schema migration" >&2
    return 1
}

# node-red service state begin
# Prints running, stopped or unknown. Unknown returns 2, or 137 when the
# query was cut.
node_red_service_state() {
    local service_json state_rc=0

    if ! command -v ubus >/dev/null 2>&1 || ! command -v node >/dev/null 2>&1; then
        echo "unknown"
        return 2
    fi
    service_json="$(run_limited "$NODE_RED_STATE_LIMIT" ubus call service list '{"name":"node-red"}')" || state_rc=$?
    if [ "$state_rc" != 0 ]; then
        echo "unknown"
        [ "$state_rc" != 137 ] || return 137
        return 2
    fi

    printf '%s' "$service_json" | node -e '
let raw = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => { raw += chunk; });
process.stdin.on("end", () => {
    try {
        const response = JSON.parse(raw);
        const isObject = (value) => value !== null && typeof value === "object" && !Array.isArray(value);
        if (!isObject(response)) {
            console.log("unknown");
            process.exitCode = 2;
            return;
        }
        if (!Object.prototype.hasOwnProperty.call(response, "node-red")) {
            console.log("stopped");
            return;
        }
        const service = response["node-red"];
        if (!isObject(service) || !isObject(service.instances)) {
            console.log("unknown");
            process.exitCode = 2;
            return;
        }
        const instances = Object.values(service.instances);
        if (instances.some((instance) => instance && instance.running === true)) {
            console.log("running");
            return;
        }
        if (instances.length === 0 || instances.every((instance) => instance && instance.running === false)) {
            console.log("stopped");
            return;
        }
        console.log("unknown");
        process.exitCode = 2;
    } catch (_) {
        console.log("unknown");
        process.exitCode = 2;
    }
});
'
}
# node-red service state end

# node-red stop wait begin
wait_for_node_red_stop() {
    local stop_timeout="$1"
    stop_wait=0
    node_red_state="unknown"

    while :; do
        if ! node_red_state="$(node_red_service_state)"; then
            return 2
        fi
        [ "$node_red_state" = "running" ] || break
        [ "$stop_wait" -lt "$stop_timeout" ] || return 1
        sleep 1
        stop_wait=$((stop_wait + 1))
    done
    [ "$node_red_state" = "stopped" ]
}
# node-red stop wait end

# node-red health wait begin
wait_for_node_red_health() {
    local health_timeout="$1" state_rc=0
    probe_elapsed=0
    # Seconds spent in a state query that was cut.
    probe_stalled=0
    node_red_state="unknown"

    while [ "$probe_elapsed" -lt "$health_timeout" ]; do
        node_red_state="$(node_red_service_state)" || state_rc=$?
        if [ "$state_rc" != 0 ]; then
            [ "$state_rc" != 137 ] || probe_stalled="${NODE_RED_STATE_LIMIT:-40}"
            return 2
        fi
        if [ "$node_red_state" = "running" ] && \
            wget -q -O /dev/null --spider "http://127.0.0.1:1880/gui" 2>/dev/null; then
            return 0
        fi
        sleep 1
        probe_elapsed=$((probe_elapsed + 1))
    done
    return 1
}
# node-red health wait end

# deploy payload lifecycle begin
hold_node_red_stopped() {
    DEPLOY_SERVICE_STATE=unknown
    "$NODE_RED_INIT" stop || true
    if wait_for_node_red_stop "${NODE_RED_STOP_TIMEOUT:-30}"; then
        DEPLOY_SERVICE_STATE=stopped
        node_red_restart_needed=0
        return 0
    fi
    node_red_restart_needed=0
    DEPLOY_RECOVERY_INCOMPLETE=1
    return 1
}

# A hold declared on stops proven earlier in the deploy (the migration's stop
# wait, the identityd quiesce) proves both again where it is declared. The
# receipt then says `hold` from current evidence; a stop that cannot be
# proven here leaves the recovery incomplete instead.
prove_hold_stops() {
    phs_rc=0
    hold_node_red_stopped || phs_rc=1
    DEPLOY_IDENTITYD_STATE=unknown
    if quiesce_identityd_instance; then
        DEPLOY_IDENTITYD_STATE=stopped
    else
        DEPLOY_RECOVERY_INCOMPLETE=1
        phs_rc=1
    fi
    return "$phs_rc"
}

# A failed reconciliation or migration whose pre-migration restore was refused
# or failed its integrity check or publication leaves the database in an
# operator-only state. Hold both services stopped and record the operator
# remedy before deploy_exit_handler runs so restore_as_found and identityd
# restoration never restart against it.
hold_failed_restore() {
    node_red_restart_needed=0 identityd_deploy_state="fatal_hold" RECONCILE_PLANNED_SCHEMA=""
    hfr_op="${1:-migration}"
    hfr_backup_dir="${backup_dir:-/data/backups/migrate}"
    swap_call writePayloadState "${PRE_STOP_ACTIVE:-}" held "the ${hfr_op} failed and the restore of its pre-migration copy was refused or failed its integrity check or publication; the database needs an operator before anything starts: check it, and restore the pre-migration copy kept in ${hfr_backup_dir} (see the deploy log). Steps: docs/operations/damaged-farm-database.md, sections 2, 3, 4(a), 5 and 6" deploy.sh >/dev/null 2>&1 || true
    printf '%s\n' "HELD: Node-RED stopped. The ${hfr_op} failed and the restore of its pre-migration copy was refused or failed its integrity check or publication. Check the database, and restore the pre-migration copy kept in ${hfr_backup_dir} (see the deploy log). Steps: docs/operations/damaged-farm-database.md, sections 2, 3, 4(a), 5 and 6." > "${DEPLOY_HELD_FILE:-${SWAP_ROOT:-/srv/node-red}/DEPLOY-HELD}" 2>/dev/null || true
    prove_hold_stops || echo "ERROR: a stop this hold relies on could not be proven again; inspect Node-RED and identityd before anything else" >&2
    echo "ERROR: ${hfr_op} failed and backup restore was refused or failed its integrity check or publication; leaving Node-RED and identityd stopped" >&2
}

# Item 3 (#636): before migrate-cli runs, the candidate's directory records
# the ledger the migration will produce and the one it starts from. A boot
# after a cut decides from the database's actual ledger (node-red.init,
# bootSchemaDecision): forward to this payload when the migration completed,
# held when it was cut part way. No record is written when nothing is
# pending; a failed write refuses the deploy before it migrates.
record_pending_switch() {
    [ -n "${DEPLOY_STAMP:-}" ] || return 0
    if ! rps_from="$(schema_compatibility_metadata)" || \
       ! rps_target="$(node -e '
const manifest = require(process.argv[1]).readMigrationManifest(process.argv[2])
  .map((entry) => ({ version: Number.parseInt(entry.name, 10), checksum: entry.checksum }))
  .sort((a, b) => a.version - b.version);
const head = manifest.length ? manifest[manifest.length - 1].version : 0;
process.stdout.write(`${head}|${manifest.map((m) => `${m.version}:${m.checksum}`).join(",")}`);
' "$TMP_DIR/lib/osi-migrate/migrations-loader.js" "$migrations_dir")"; then
        echo "ERROR: could not read the schema ledgers for the pending switch record; refusing before migrating" >&2
        return 1
    fi
    [ "$rps_target" != "$rps_from" ] || return 0
    # Rule (g): the fingerprints of the new bodies pending migrations give
    # objects the installed (old) payload's boot node recreates, read from
    # that payload's own sync-init-fn. When they cannot be derived the record
    # says so, and a boot after a cut part way holds.
    if ! rps_owned="$(node "$TMP_DIR/lib/osi-migrate/boot-owned-fingerprints.js" "${SWAP_ROOT:-/srv/node-red}/flows.json" "$migrations_dir" "$DB_PATH" 2>/dev/null)" || [ -z "$rps_owned" ]; then
        echo "WARN: could not derive what the installed payload's boot node rewrites; a cut during the migration will hold the gateway until the deploy runs again" >&2
        rps_owned=null
    fi
    if ! swap_call writePendingSwitch "$DEPLOY_STAMP" "${rps_target%%|*}" "${rps_target#*|}" "${rps_from%%|*}" "${rps_from#*|}" "$rps_owned" "${SERVED_STAMP:-}" >/dev/null || \
       ! swap_call clearOtherPendingSwitches "$DEPLOY_STAMP" >/dev/null; then
        echo "ERROR: could not record the pending switch to payloads/$DEPLOY_STAMP; refusing before migrating" >&2
        return 1
    fi
    echo "OK: pending switch to payloads/$DEPLOY_STAMP recorded (schema ${rps_from%%|*} -> ${rps_target%%|*})"
}

schema_compatibility_metadata() {
    if [ ! -f "$DB_PATH" ]; then
        echo "ERROR: missing database; refusing compatibility read" >&2
        return 1
    fi
    if schema_compatibility_metadata_raw="$(sqlite3 -readonly "$DB_PATH" "SELECT COALESCE((SELECT MAX(version) FROM schema_migrations WHERE status='applied'),0) || '|' || COALESCE((SELECT group_concat(version || ':' || checksum, ',') FROM (SELECT version, checksum FROM schema_migrations WHERE status='applied' ORDER BY version)), '')" 2>/dev/null)"; then
        printf '%s\n' "$schema_compatibility_metadata_raw"
        return 0
    fi
    if ! scm_table="$(sqlite3 -readonly "$DB_PATH" "SELECT 1 FROM sqlite_master WHERE type='table' AND name='schema_migrations' LIMIT 1;" 2>/dev/null)"; then
        echo "ERROR: could not inspect compatibility catalog" >&2
        return 1
    fi
    if [ "$scm_table" = 1 ]; then
        echo "ERROR: could not read schema_migrations compatibility metadata" >&2
        return 1
    fi
    echo '0|'
}

write_payload_compatibility() {
    compatibility_stamp="$1"
    if ! compatibility_metadata="$(schema_compatibility_metadata)"; then
        return 1
    fi
    compatibility_head="${compatibility_metadata%%|*}"
    compatibility_ledger="${compatibility_metadata#*|}"
    if ! swap_call writeCompatibility "$compatibility_stamp" "$compatibility_head" "$compatibility_ledger" >/dev/null; then
        echo "ERROR: could not record schema compatibility for payload $compatibility_stamp" >&2
        return 1
    fi
}

verify_payload_db_compatibility() {
    compatibility_stamp="$1"
    compatibility_mode="${2:-full}"
    if ! swap_call verifyPair "$compatibility_stamp" >/dev/null; then
        echo "ERROR: retained payload $compatibility_stamp is missing a complete flows+GUI pair" >&2
        return 1
    fi
    if ! compatibility_metadata="$(schema_compatibility_metadata)"; then
        echo "ERROR: could not read migrated database compatibility metadata" >&2
        return 1
    fi
    compatibility_head="${compatibility_metadata%%|*}"
    compatibility_ledger="${compatibility_metadata#*|}"
    if ! swap_call verifyCompatibility "$compatibility_stamp" "$compatibility_head" "$compatibility_ledger" >/dev/null; then
        echo "ERROR: retained payload $compatibility_stamp was recorded for a different schema head/ledger" >&2
        return 1
    fi
    if [ "$compatibility_mode" = "full" ]; then
        if ! node "$TMP_DIR/scripts/verify-head-cli.js" "$DB_PATH" --migrations-dir "$migrations_dir" >/dev/null; then
            echo "ERROR: retained payload $compatibility_stamp was not proven compatible with the migrated database" >&2
            return 1
        fi
    elif [ "$compatibility_mode" != "retained" ]; then
        echo "ERROR: unknown payload compatibility verification mode: $compatibility_mode" >&2
        return 1
    fi
    return 0
}

# osi-server.cloud.firmware_version follows the active payload. node-red.init
# reads it when Node-RED starts and exports it as FIRMWARE_VERSION, so it is
# written right after each switch to the new payload and before the restart
# that starts it, and put back right before each switch to the previous payload
# (or the removal of a failed first payload). None of these functions ever
# fails the deploy: no uci, no osi-server.cloud section, an unknown version or
# a failed write is logged and the deploy carries on.
capture_previous_firmware_version() {
    FW_PREV=""
    FW_PREV_SET=0
    command -v uci >/dev/null 2>&1 || return 0
    if cpf_value="$(uci -q get osi-server.cloud.firmware_version 2>/dev/null)"; then
        FW_PREV="$cpf_value"
        FW_PREV_SET=1
    fi
    return 0
}

apply_release_firmware_version() {
    arf_version="$1"
    if [ -z "$arf_version" ]; then
        echo "WARN: release version unknown; osi-server.cloud.firmware_version left unchanged" >&2
        return 0
    fi
    if ! command -v uci >/dev/null 2>&1; then
        echo "WARN: uci not found; osi-server.cloud.firmware_version left unchanged" >&2
        return 0
    fi
    if ! uci -q get osi-server.cloud >/dev/null 2>&1; then
        echo "WARN: UCI section osi-server.cloud is missing; firmware_version left unchanged" >&2
        return 0
    fi
    if [ "${FW_PREV_SET:-0}" = "1" ] && [ "$FW_PREV" = "$arf_version" ]; then
        echo "OK: osi-server.cloud.firmware_version already $arf_version"
        return 0
    fi
    if uci set "osi-server.cloud.firmware_version=$arf_version" && uci commit osi-server; then
        FW_WRITTEN=1
        echo "OK: osi-server.cloud.firmware_version ${FW_PREV:-unset} -> $arf_version (read by the next Node-RED start)"
    else
        uci -q revert osi-server.cloud.firmware_version >/dev/null 2>&1 || true
        echo "WARN: could not write osi-server.cloud.firmware_version; it stays ${FW_PREV:-unset}" >&2
    fi
    return 0
}

restore_previous_firmware_version() {
    [ "${FW_WRITTEN:-0}" = "1" ] || return 0
    if ! command -v uci >/dev/null 2>&1; then
        echo "WARN: uci not found; could not restore osi-server.cloud.firmware_version" >&2
        return 0
    fi
    # An empty previous value is treated as unset: never write an empty value.
    if [ "${FW_PREV_SET:-0}" = "1" ] && [ -n "$FW_PREV" ]; then
        if uci set "osi-server.cloud.firmware_version=$FW_PREV" && uci commit osi-server; then
            FW_WRITTEN=0
            echo "OK: osi-server.cloud.firmware_version restored to $FW_PREV"
            return 0
        fi
    elif uci -q delete osi-server.cloud.firmware_version && uci commit osi-server; then
        FW_WRITTEN=0
        echo "OK: osi-server.cloud.firmware_version removed again (it was unset)"
        return 0
    fi
    uci -q revert osi-server.cloud.firmware_version >/dev/null 2>&1 || true
    echo "WARN: could not restore osi-server.cloud.firmware_version to ${FW_PREV:-unset}" >&2
    return 0
}

restart_previous_payload() {
    if [ -z "${PREV_STAMP:-}" ]; then
        echo "ERROR: no previous payload is available for a safe restart" >&2
        return 1
    fi
    if ! verify_payload_db_compatibility "$PREV_STAMP" retained; then
        return 1
    fi
    restore_previous_firmware_version
    if ! swap_call flipTo "$PREV_STAMP" "$GUI_ROOT" >/dev/null; then
        echo "ERROR: retained paired payload activation failed; Node-RED remains stopped" >&2
        return 1
    fi
    if ! swap_call verifyPair "$PREV_STAMP" "$GUI_ROOT" >/dev/null; then
        echo "ERROR: restored payload pair could not be verified after activation; Node-RED remains stopped" >&2
        return 1
    fi
    swap_call writePayloadState "$PREV_STAMP" healthy "returned to after payloads/${DEPLOY_STAMP:-?} failed" deploy.sh >/dev/null || true
    if ! repair_health_start restart; then
        echo "ERROR: Node-RED failed to restart on the restored payload pair; leaving it stopped" >&2
        return 1
    fi
    rollback_health_timeout="${NODE_RED_HEALTH_TIMEOUT:-30}"
    case "$rollback_health_timeout" in
        ''|*[!0-9]*|0) rollback_health_timeout=30 ;;
    esac
    if ! wait_for_node_red_health "$rollback_health_timeout"; then
        echo "ERROR: Node-RED was not ready after restoring the retained payload pair; leaving it stopped" >&2
        return 1
    fi
    if [ -n "${DEPLOY_STAMP:-}" ] && [ "$DEPLOY_STAMP" != "$PREV_STAMP" ] && \
        ! swap_call discardPayload "$DEPLOY_STAMP" >/dev/null; then
        echo "ERROR: failed activated payload could not be discarded after verified rollback" >&2
        return 1
    fi
    node_red_restart_needed=0
    ROLLBACK_RESTORED=1
    DEPLOY_RECOVERY_INCOMPLETE=0
    DEPLOY_SERVICE_STATE=running
    PAYLOAD_FLIPPED=0
    echo "OK: rollback Node-RED readiness confirmed after ${probe_elapsed:-0}s"
    return 0
}
cleanup_failed_first_payload() {
    [ -n "${DEPLOY_STAMP:-}" ] || return 0
    echo "--- Clean up failed first payload activation ---"
    if hold_node_red_stopped; then
        echo "OK: Node-RED stopped before removing the first-deploy payload"
    else
        echo "ERROR: could not prove Node-RED stopped while cleaning up the first-deploy payload" >&2
    fi
    restore_previous_firmware_version
    swap_call deactivate "$DEPLOY_STAMP" "$GUI_ROOT" >/dev/null || true
    swap_call discardPayload "$DEPLOY_STAMP" >/dev/null || true
    PAYLOAD_FLIPPED=0
    node_red_restart_needed=0
    echo "OK: first-deploy flows+GUI payload removed; Node-RED restart suppressed"
}
# deploy payload lifecycle end

# NEW-23 and #651 (S7): the live database is checked as it is, before the
# deploy writes anything to it, and a damaged one is refused untouched. The
# check reads through a read-only connection: a normal sqlite3 connection
# that is the last one to close a WAL database checkpoints it on close,
# rewriting the damaged file and removing its -wal. A read-only reader may
# create or rebuild -shm (the WAL index, no data of its own). It runs in the
# preflight with Node-RED still running (busy timeout), and again before the
# pre-migration checkpoint, which therefore never touches a refused file.
DAMAGED_DB_DOC="docs/operations/damaged-farm-database.md"
check_live_db_readonly() {
    if [ -e "$DB_PATH.osi-recovery" ] || [ -L "$DB_PATH.osi-recovery" ]; then
        if [ ! -f "$DB_PATH" ] || ! node - "$DB_PATH.osi-recovery" <<'NODE'
const fs = require('fs'), path = require('path');
const marker = process.argv[2];
try {
  if (!fs.lstatSync(marker).isDirectory() || fs.lstatSync(marker).isSymbolicLink()) throw Error('not an owned hold');
  const record = JSON.parse(fs.readFileSync(path.join(marker, 'receipt.json'), 'utf8'));
  const names = ['osi-identityd', 'node-red'];
  if (record.kind !== 'legacy-device-fk' || record.phase !== 'disabled' || !Array.isArray(record.services) || record.services.length !== names.length || record.services.some((s,i) => s.name !== names[i] || typeof s.enabled !== 'boolean')) throw Error('incomplete writer hold');
} catch (error) { console.error('HELD: ' + error.message); process.exit(1); }
NODE
        then
            echo "HELD: Database recovery is incomplete. Inspect $DB_PATH.osi-recovery and follow .claude/skills/osi-live-ops-runbook/references/repair.md#legacy-device-foreign-key-repair before deploying." >&2
            return 1
        fi
        for repair_service in osi-identityd node-red; do
            if /etc/init.d/"$repair_service" enabled; then
                echo "HELD: writer autostart changed during repair; preserve the hold" >&2
                return 1
            else
                repair_enabled_status=$?
                if [ "$repair_enabled_status" -ne 1 ]; then
                    echo "HELD: cannot prove writer autostart disabled; preserve the hold" >&2
                    return 1
                fi
            fi
        done
    fi
    if [ -e "$DB_PATH.legacy-device-fk-writer-hold" ] || [ -L "$DB_PATH.legacy-device-fk-writer-hold" ]; then
        echo "HELD: historical repair writer hold; inspect its receipt and follow .claude/skills/osi-live-ops-runbook/references/repair.md#legacy-device-foreign-key-repair" >&2
        return 1
    fi
    if [ -e "$DB_PATH.legacy-device-fk-repair.lock" ] || [ -L "$DB_PATH.legacy-device-fk-repair.lock" ]; then
        echo "ERROR: incomplete offline legacy device FK repair. Keep writers stopped and inspect its retained receipt; follow .claude/skills/osi-live-ops-runbook/references/repair.md#legacy-device-foreign-key-repair. This check applied no database repair or migration; SQLite may rebuild -shm." >&2
        return 1
    fi
    if [ ! -e "$DB_PATH" ]; then
        for cldb_suffix in '' -wal -shm -journal .legacy-device-fk-writer-hold; do
            if [ -e "$DB_PATH$cldb_suffix" ] || [ -L "$DB_PATH$cldb_suffix" ]; then
                echo "ERROR: missing database with recovery evidence at $DB_PATH$cldb_suffix; preserve it and investigate. No database repair or migration was applied." >&2
                return 1
            fi
        done
        return 0
    fi
    command -v sqlite3 >/dev/null 2>&1 || ensure_sqlite3_cli || return 1
    if ! cldb_result="$(sqlite3 -readonly -cmd '.timeout 30000' "$DB_PATH" 'PRAGMA integrity_check;' 2>&1)"; then
        echo "ERROR: $DB_PATH could not be opened for its integrity check: $(printf '%s' "$cldb_result" | head -n 2). This check applied no database repair or migration; SQLite may rebuild -shm. Copy the database with its -wal and -shm files before anything else, and follow $DAMAGED_DB_DOC." >&2
        return 1
    fi
    if [ "$cldb_result" != "ok" ]; then
        echo "ERROR: $DB_PATH failed its integrity check: $(printf '%s' "$cldb_result" | head -n 3). This check applied no database repair or migration; SQLite may rebuild -shm. Copy the database with its -wal and -shm files before anything else, and follow $DAMAGED_DB_DOC." >&2
        return 1
    fi
    # EB19: read-only and before checkpoints, ledger writes or payload changes.
    if ! cldb_legacy="$(sqlite3 -readonly -cmd '.timeout 30000' "$DB_PATH" "SELECT type, name, tbl_name, sql FROM sqlite_master WHERE type IN ('table','trigger','index','view') AND ((' ' || lower(coalesce(sql,'')) || ' ') GLOB ('*[^a-z0-9_$' || char(128) || '-' || char(1114111) || ']devices_old[^a-z0-9_$' || char(128) || '-' || char(1114111) || ']*') OR lower(tbl_name) = 'devices_old') ORDER BY type, name" 2>&1)"; then
        echo "ERROR: could not inspect the legacy device catalog: $cldb_legacy. Run scripts/repair-legacy-device-fk.js <db> --report offline; follow .claude/skills/osi-live-ops-runbook/references/repair.md#legacy-device-foreign-key-repair. This check applied no database repair or migration; SQLite may rebuild -shm." >&2
        return 1
    fi
    if [ -n "$cldb_legacy" ]; then
        echo "ERROR: legacy devices_old catalog references. Run scripts/repair-legacy-device-fk.js <db> --report offline; follow .claude/skills/osi-live-ops-runbook/references/repair.md#legacy-device-foreign-key-repair. This check applied no database repair or migration; SQLite may rebuild -shm." >&2
        return 1
    fi
}

checkpoint_live_db() {
    # Check first: a refused database is never checkpointed.
    if ! check_live_db_readonly; then
        return 1
    fi
    if ! sqlite3 "$DB_PATH" "PRAGMA wal_checkpoint(TRUNCATE);" >/dev/null; then
        echo "ERROR: failed to checkpoint $DB_PATH before migration" >&2
        echo "See docs/operations/damaged-farm-database.md (osi-os repository) before deploying again." >&2
        return 1
    fi
    if ! integrity="$(sqlite3 "$DB_PATH" "PRAGMA integrity_check;")"; then
        echo "ERROR: failed to run integrity_check on $DB_PATH before migration" >&2
        echo "See docs/operations/damaged-farm-database.md (osi-os repository) before deploying again." >&2
        return 1
    fi
    if [ "$integrity" != "ok" ]; then
        echo "ERROR: $DB_PATH integrity_check failed before migration: $integrity" >&2
        echo "See docs/operations/damaged-farm-database.md (osi-os repository) before deploying again." >&2
        return 1
    fi
}

# Checks a fetched CHECKSUMS.json ($1 = manifest) or the files it names
# ($1 = files: each one present with its SHA-256, no unnamed .sql beside
# them) in directory $2; $3 is the repo path printed in each ERROR line.
check_fetched_manifest() {
    node -e '
        const [modulePath, mode, dir, label] = process.argv.slice(1);
        try {
            const loader = require(modulePath);
            if (mode === "manifest") {
                for (const entry of loader.readMigrationManifest(dir)) console.log(entry.name);
            } else if (mode === "files") {
                loader.loadMigrationCorpus(dir);
            } else { throw new Error("unknown manifest validation mode"); }
        } catch (error) {
            console.error("ERROR: " + label + ": " + error.message);
            process.exit(1);
        }
    ' "$TMP_DIR/lib/osi-migrate/migrations-loader.js" "$1" "$2" "$3"
}

# Fails, naming the file, when a fetched runner file's bytes differ from the
# SHA-256 that scripts/deploy-runner-checksums.json (fetched from the same
# source) records for it. A download cut short can still parse: a prefix
# that ends between two statements loses module.exports or a CLI block
# without a syntax error (#762).
check_fetched_runner_checksums() {
    node -e '
        const crypto = require("crypto");
        const fs = require("fs");
        const path = require("path");
        const [manifestFile, root, ...files] = process.argv.slice(1);
        let manifest;
        try {
            manifest = JSON.parse(fs.readFileSync(manifestFile, "utf8"));
            if (!manifest || typeof manifest !== "object" || Array.isArray(manifest)) throw new Error("not an object");
        } catch (error) {
            console.error("ERROR: " + manifestFile + " is unreadable (truncated or altered download): " + error.message);
            process.exit(1);
        }
        let failed = false;
        for (const file of files) {
            const rel = path.relative(root, file);
            const expected = manifest[rel];
            if (typeof expected !== "string") {
                console.error("ERROR: " + file + " has no checksum in deploy-runner-checksums.json");
                failed = true;
                continue;
            }
            let actual;
            try {
                actual = crypto.createHash("sha256").update(fs.readFileSync(file)).digest("hex");
            } catch (error) {
                console.error("ERROR: " + file + " is missing (" + (error.code || error.message) + ")");
                failed = true;
                continue;
            }
            if (actual !== expected) {
                console.error("ERROR: " + file + " does not match its checksum (truncated or altered download)");
                failed = true;
            }
        }
        process.exit(failed ? 1 : 0);
    ' "$TMP_DIR/scripts/deploy-runner-checksums.json" "$TMP_DIR" "$@"
}

# Fails, naming the file, when a fetched JavaScript file is missing, empty or
# does not parse as a CommonJS module (a truncated download usually does not).
check_fetched_js_files() {
    node -e '
        const fs = require("fs");
        const vm = require("vm");
        let failed = false;
        for (const file of process.argv.slice(1)) {
            let source;
            try {
                source = fs.readFileSync(file, "utf8");
            } catch (error) {
                console.error("ERROR: " + file + " is missing (" + (error.code || error.message) + ")");
                failed = true;
                continue;
            }
            if (source.trim() === "") {
                console.error("ERROR: " + file + " is empty");
                failed = true;
                continue;
            }
            try {
                new vm.Script("(function (exports, require, module, __filename, __dirname) {" + source.replace(/^#!.*/, "") + "\n})", { filename: file });
            } catch (error) {
                console.error("ERROR: " + file + " does not parse (truncated or altered download): " + error.message);
                failed = true;
            }
        }
        process.exit(failed ? 1 : 0);
    ' "$@"
}

fetch_migration_runner() {
    migrations_dir="$TMP_DIR/database/migrations/ordered"
    if ! mkdir -p "$migrations_dir" "$TMP_DIR/scripts" "$TMP_DIR/lib/osi-migrate"; then
        echo "ERROR: could not create the migration runner directories under $TMP_DIR" >&2
        return 1
    fi

    fetch_required "Migration runner checksums" \
        "scripts/deploy-runner-checksums.json" \
        "$TMP_DIR/scripts/deploy-runner-checksums.json" || return 1
    fetch_required "Migration manifest parser" \
        "lib/osi-migrate/migration-manifest.js" \
        "$TMP_DIR/lib/osi-migrate/migration-manifest.js" || return 1
    fetch_required "Migration corpus loader" \
        "lib/osi-migrate/migrations-loader.js" \
        "$TMP_DIR/lib/osi-migrate/migrations-loader.js" || return 1
    check_fetched_js_files "$TMP_DIR/lib/osi-migrate/migration-manifest.js" "$TMP_DIR/lib/osi-migrate/migrations-loader.js" || return 1
    check_fetched_runner_checksums "$TMP_DIR/lib/osi-migrate/migration-manifest.js" "$TMP_DIR/lib/osi-migrate/migrations-loader.js" || return 1

    fetch_required "Migration checksum manifest" \
        "database/migrations/ordered/CHECKSUMS.json" \
        "$migrations_dir/CHECKSUMS.json" || return 1
    migration_names="$(check_fetched_manifest manifest "$migrations_dir" database/migrations/ordered)" || return 1

    for migration in $migration_names; do
        fetch_required "Migration $migration" \
            "database/migrations/ordered/$migration" \
            "$migrations_dir/$migration" || return 1
    done
    # Keep the early transfer guard; runtime independently validates the same corpus.
    check_fetched_manifest files "$migrations_dir" database/migrations/ordered || return 1

    # The positional parameters collect every fetched runner file for the
    # parse check below, so a file that is absent after a reported download
    # is named too.
    set --
    for script in \
        baseline-existing-db.js \
        repair-sync-outbox-v2.js \
        migrate-cli.js \
        semantic-schema-compare.js \
        restamp-fingerprints.js \
        verify-head-cli.js \
        verify-runtime-schema-parity.js \
        verify-devices-rebuild-fence.js
    do
        fetch_required "Migration script $script" "scripts/$script" "$TMP_DIR/scripts/$script" || return 1
        set -- "$@" "$TMP_DIR/scripts/$script"
    done

    for module in \
        add-column-compat.js \
        backup.js \
        boot-owned-fingerprints.js \
        fingerprints.js \
        index.js \
        ledger.js \
        legacy-device-catalog.js \
        recovery-hold.js \
        runner-iface.js \
        runner.js \
        sql-normalize.js
    do
        fetch_required "Migration runner module $module" "lib/osi-migrate/$module" "$TMP_DIR/lib/osi-migrate/$module" || return 1
        set -- "$@" "$TMP_DIR/lib/osi-migrate/$module"
    done
    check_fetched_js_files "$@" || return 1
    check_fetched_runner_checksums "$@" || return 1
    MIGRATION_RUNNER_AVAILABLE=1
}

# Fetched lazily — only when run_schema_migration's own cheap checksum probe
# (below) finds a foreign-numbered ledger — so a normal main-numbered deploy
# never pulls this extra payload. Depends on scripts/migrate-cli.js,
# scripts/baseline-existing-db.js, scripts/semantic-schema-compare.js, and
# lib/osi-migrate/*, all already fetched by fetch_migration_runner above.
fetch_reconciliation_assets() {
    fetch_required "Ledger numbering reconciliation tool" \
        "scripts/reconcile-ledger-numbering.js" \
        "$TMP_DIR/scripts/reconcile-ledger-numbering.js" || return 1
    check_fetched_runner_checksums "$TMP_DIR/scripts/reconcile-ledger-numbering.js" || return 1

    lineage_fixtures_dir="$TMP_DIR/scripts/fixtures/lineages"
    mkdir -p "$lineage_fixtures_dir" || return 1
    for lineage in agrolink bovey; do
        mkdir -p "$lineage_fixtures_dir/$lineage" || return 1
        fetch_required "Lineage fixture manifest ($lineage)" \
            "scripts/fixtures/lineages/$lineage/CHECKSUMS.json" \
            "$lineage_fixtures_dir/$lineage/CHECKSUMS.json" || return 1
        fixture_names="$(check_fetched_manifest manifest "$lineage_fixtures_dir/$lineage" "scripts/fixtures/lineages/$lineage")" || return 1
        for fixture in $fixture_names; do
            fetch_required "Lineage fixture $lineage/$fixture" \
                "scripts/fixtures/lineages/$lineage/$fixture" \
                "$lineage_fixtures_dir/$lineage/$fixture" || return 1
        done
        check_fetched_manifest files "$lineage_fixtures_dir/$lineage" "scripts/fixtures/lineages/$lineage" || return 1
    done
}

run_schema_migration() {
    echo "--- Edge schema migration runner ---"
    check_live_db_readonly || return 1
    if [ ! -e "$DB_PATH" ]; then
        echo "SKIP: no live database at $DB_PATH"
        return 0
    fi
    if ! ensure_sqlite3_cli; then
        return 1
    fi
    if ! check_live_db_readonly; then
        return 1
    fi
    if ! command -v node >/dev/null 2>&1; then
        echo "ERROR: node is required for schema migrations" >&2
        return 1
    fi

    if ! fetch_migration_runner; then
        echo "ERROR: the migration runner could not be fetched and verified; refusing schema migration (Node-RED was not stopped)" >&2
        return 1
    fi

    backup_dir="${MIGRATE_BACKUP_DIR:-/data/backups/migrate}"
    if ! mkdir -p "$backup_dir"; then
        echo "ERROR: could not create the migration backup directory $backup_dir; refusing schema migration (Node-RED was not stopped)" >&2
        return 1
    fi

    # Best-effort self-heal prune BEFORE the disk gate below: an already-full
    # machine may have accumulated .premigrate- backups from prior deploys.
    # --prune-only touches only backup FILES in backup_dir, never the DB, so
    # it is safe to run with Node-RED still up. A prune failure must not
    # block deploy.
    node "$TMP_DIR/scripts/migrate-cli.js" "$DB_PATH" --backup-dir "$backup_dir" --prune-only || true

    # Disk preflight (fail-fast, leaves Node-RED running): refuse to start a
    # migration that cannot safely complete (fresh backup + in-place apply)
    # for lack of free space. BusyBox has no `stat`; use O(1) `ls -ln` for
    # size instead of `wc -c`.
    db_bytes=$(ls -ln "$DB_PATH" | awk '{print $5}')
    # An empty value reads as 0 in shell arithmetic and would quietly shrink
    # the gate to its margin.
    case "$db_bytes" in
        ''|*[!0-9]*)
            echo "ERROR: could not read the size of $DB_PATH for the disk preflight; refusing schema migration (Node-RED was not stopped)" >&2
            return 1
            ;;
    esac
    if [ -e "$DB_PATH-wal" ]; then
        wal_bytes=$(ls -ln "$DB_PATH-wal" | awk '{print $5}')
        case "$wal_bytes" in
            ''|*[!0-9]*)
                echo "ERROR: could not read the size of $DB_PATH-wal for the disk preflight; refusing schema migration (Node-RED was not stopped)" >&2
                return 1
                ;;
        esac
        db_bytes=$((db_bytes + wal_bytes))
    fi
    # BusyBox `df` wraps long device names onto their own line, pushing every
    # field right by one; Available is the 3rd-from-last field, NOT $4 (same
    # wrap-safe idiom as the mount-point comparison at deploy.sh:82-83).
    avail_kb=$(df -k "$backup_dir" | tail -1 | awk '{print $(NF-2)}')
    db_kb=$(( (db_bytes + 1023) / 1024 ))
    margin_mb="${MIGRATE_MIN_FREE_MARGIN_MB:-128}"
    # The copy taken here, the runner's own copy, and the one a restore writes
    # beside the database when the migration fails.
    req_kb=$(( 3 * db_kb + margin_mb * 1024 ))
    case "$avail_kb" in
        ''|*[!0-9]*)
            echo "WARNING: could not parse available disk space for $backup_dir; proceeding without a disk preflight gate" >&2
            ;;
        *)
            # Copies earlier migrations left: each about the database's size.
            # They already use the space df reports; listed so an operator
            # who is short knows what can go.
            copies_kb=0
            copies=""
            for copy in "$backup_dir"/"$(basename "$DB_PATH")".premigrate-* "$DB_PATH".bak-*; do
                [ -f "$copy" ] || continue
                copy_bytes=$(ls -ln "$copy" | awk '{print $5}')
                case "$copy_bytes" in ''|*[!0-9]*) continue ;; esac
                copies_kb=$((copies_kb + (copy_bytes + 1023) / 1024))
                copies="$copies $copy"
            done
            # Payloads staged by earlier deploys and not removed above.
            stale_kb=0
            stale_list="$(swap_call staleStageSizes "${DEPLOY_STAMP:-}" 2>/dev/null || true)"
            if [ -n "$stale_list" ]; then
                stale_kb="$(printf '%s\n' "$stale_list" | awk '{ kb += $2 } END { print kb + 0 }')"
                copies="$copies $(printf '%s\n' "$stale_list" | awk -v root="$PAYLOADS_ROOT" '{ printf "%s/%s ", root, $1 }')"
                copies_kb=$((copies_kb + stale_kb))
            fi
            echo "Disk: need ~${req_kb}KB (three times the database plus ${margin_mb}MB) on $backup_dir, have ${avail_kb}KB; earlier database copies and staged payloads take ${copies_kb}KB"
            if [ "$avail_kb" -lt "$req_kb" ]; then
                echo "ERROR: insufficient disk for a safe schema migration on $backup_dir: need ~${req_kb}KB, have ${avail_kb}KB" >&2
                if [ -n "$copies" ]; then
                    echo "Earlier database copies and staged payloads (${copies_kb}KB):$copies; removing the ones no longer needed frees that space" >&2
                fi
                echo "Free space (prune old $backup_dir/*.premigrate-*, $DB_PATH.bak-*, /data/db/backups/*, check DB growth/logs) and re-deploy" >&2
                return 1
            fi
            ;;
    esac

    if [ -n "${PREV_STAMP:-}" ]; then
        if [ "${PREV_CAPTURED:-0}" = "1" ] && ! swap_call compatibilityExists "$PREV_STAMP" >/dev/null 2>&1; then
            if ! write_payload_compatibility "$PREV_STAMP"; then
                echo "ERROR: could not record the retained payload's pre-migration schema compatibility" >&2
                return 1
            fi
        elif ! swap_call compatibilityExists "$PREV_STAMP" >/dev/null; then
            echo "ERROR: retained payload $PREV_STAMP has no immutable schema compatibility metadata; refusing migration" >&2
            return 1
        fi
    fi

    # What a refused deploy returns to: the schema, the active payload and
    # whether Node-RED ran, as this deploy found them (restore_as_found).
    PRE_STOP_SCHEMA="$(schema_compatibility_metadata 2>/dev/null || true)"
    PRE_STOP_ACTIVE="$(swap_call currentStamp 2>/dev/null || true)"
    # Unknown counts as running: a refusal then restarts rather than leaves stopped.
    PRE_STOP_RUNNING=1
    [ "$(node_red_service_state 2>/dev/null || true)" != stopped ] || PRE_STOP_RUNNING=0
    node_red_restart_needed=1

    echo "--- Stop Node-RED for schema migration ---"
    if /etc/init.d/node-red stop; then
        echo "OK"
    else
        echo "ERROR: failed to stop Node-RED before schema migration" >&2
        return 1
    fi
    NODE_RED_STOP_TIMEOUT="${NODE_RED_STOP_TIMEOUT:-30}"
    case "$NODE_RED_STOP_TIMEOUT" in
        ''|*[!0-9]*|0) NODE_RED_STOP_TIMEOUT=30 ;;
    esac
    if wait_for_node_red_stop "$NODE_RED_STOP_TIMEOUT"; then
        :
    else
        stop_wait_rc=$?
        if [ "$stop_wait_rc" = "1" ]; then
            echo "ERROR: Node-RED service did not stop within ${NODE_RED_STOP_TIMEOUT}s; refusing schema migration" >&2
        else
            echo "ERROR: could not determine Node-RED service state after stop; refusing schema migration" >&2
        fi
        return 1
    fi

    if ! checkpoint_live_db; then
        return 1
    fi
    # Everything from here to the matching "# schema decision end" marker is
    # the schema decision itself: which ledger path this database takes, and
    # the apply/verify that follows. scripts/test-deploy-fresh-install.js
    # extracts this exact fragment and runs it with real sqlite3 and real
    # node against a temp DB_DIR, the same way
    # scripts/test-deploy-reconcile-probe.js runs the nested probe fragment,
    # so the fresh-install path is covered by the shipped shell text rather
    # than a JS re-implementation of it. Keep the markers on their own lines.
    # schema decision begin
    if ! ledger_present="$(sqlite3 "$DB_PATH" "SELECT 1 FROM sqlite_master WHERE type='table' AND name='schema_migrations' LIMIT 1;")"; then
        echo "ERROR: failed to inspect schema_migrations ledger before migration" >&2
        return 1
    fi
    ledger_rows="0"
    if [ "$ledger_present" = "1" ]; then
        if ! ledger_rows="$(sqlite3 "$DB_PATH" "SELECT COUNT(*) FROM schema_migrations;")"; then
            echo "ERROR: failed to inspect schema_migrations rows before migration" >&2
            return 1
        fi
    fi
    if [ "$ledger_rows" != "0" ]; then
        echo "SKIP: schema_migrations ledger already has rows"

        # Foreign-numbered ledger detection (osi-os stabilization plan §3.5c):
        # a device that ran the AgroLink or Bovey/Valve-focused line has
        # schema_migrations rows whose version numbers collide with main's
        # own (e.g. v22 is journal_catalog_v2 there, valve_control on main).
        #
        # A cheap, read-only probe compares EVERY applied ledger row above
        # the shared 0001-0021 prefix against main's own checksum for that
        # SAME version number, and decides to reconcile at the FIRST
        # mismatch. This used to compare only MIN(version) WHERE version >
        # 21 against main's checksum for that one row — but a lineage whose
        # early foreign-numbered versions happen to be byte-identical to
        # main's own migrations at those same numbers slips straight past a
        # single-row probe (osi-os stabilization program, PR-L / external
        # consult Q1, 2026-09-16: Bovey's 0022-0024 collide with AND
        # byte-match main; only 0025's header-comment-only checksum
        # differs). That gateway's deploy never ran reconciliation and
        # lib/osi-migrate/runner.js later refused applyPending with
        # repair_required at version 25.
        #
        # A main-numbered gateway's checksums already agree at every row, so
        # it still falls straight through this block untouched (the fast
        # path): ONE read-only sqlite3 query for the whole ledger, and ONE
        # node invocation that loads the manifest once and returns as soon
        # as it finds a mismatch (empty output = none found).
        # reconcile probe begin
        recon_probe_failed=""
        recon_ledger_rows="$(sqlite3 "$DB_PATH" "SELECT version, checksum FROM schema_migrations WHERE version > 21 ORDER BY version;")" || recon_probe_failed="ledger"
        recon_probe_version="$(printf '%s\n' "$recon_ledger_rows" | node -e "const fs=require('fs'); const manifest=require(process.argv[1]).readMigrationManifest(process.argv[2]); const lines=fs.readFileSync(0, 'utf8').split('\n').map((l) => l.trim()).filter(Boolean); for (const line of lines) { const sep=line.indexOf('|'); if (sep===-1) continue; const version=line.slice(0, sep); const ledgerChecksum=line.slice(sep + 1); const padded=String(Number(version)).padStart(4,'0'); const entry=manifest.find((e) => e.name.startsWith(padded + '__')); const mainChecksum=entry ? entry.checksum : ''; if (mainChecksum && mainChecksum !== ledgerChecksum) { process.stdout.write(version); process.exit(0); } }" "$TMP_DIR/lib/osi-migrate/migrations-loader.js" "$migrations_dir")" || recon_probe_failed="${recon_probe_failed:-compare}"
        # reconcile probe end
        case "$recon_probe_failed" in
            ledger)
                echo "ERROR: could not read the schema_migrations ledger for the reconciliation probe; aborting schema migration" >&2
                return 1
                ;;
            compare)
                echo "ERROR: the reconciliation probe could not compare the ledger with CHECKSUMS.json; aborting schema migration" >&2
                return 1
                ;;
        esac
        if [ -n "$recon_probe_version" ]; then
            echo "--- Foreign-numbered schema_migrations ledger detected (v$recon_probe_version checksum mismatch vs main); running ledger numbering reconciliation ---"
            if ! fetch_reconciliation_assets; then
                echo "ERROR: could not fetch the ledger numbering reconciliation assets; aborting schema migration" >&2
                return 1
            fi
            # #759: the reconcile rewrites ledger rows only (no DDL), so the
            # schema the old payload ran on is unchanged. It writes the ledger
            # it is about to commit to RECONCILE_PLANNED_SCHEMA first; a deploy
            # cut or refused while it runs accepts that ledger as "as found"
            # (restore_as_found), and so does one cut or refused after it,
            # before the first migration commits.
            RECONCILE_PLANNED_SCHEMA="$TMP_DIR/reconcile-planned-schema"
            rm -f "$RECONCILE_PLANNED_SCHEMA"
            if node "$TMP_DIR/scripts/reconcile-ledger-numbering.js" "$DB_PATH" \
                --migrations-dir "$migrations_dir" \
                --fixtures-dir "$TMP_DIR/scripts/fixtures/lineages" \
                --backup-dir "$backup_dir" \
                --planned-schema-out "$RECONCILE_PLANNED_SCHEMA" \
                --apply
            then
                :
            else
                reconcile_rc=$?
                if [ "$reconcile_rc" = "3" ]; then
                    hold_failed_restore "ledger numbering reconciliation"
                    return 1
                fi
                echo "ERROR: ledger numbering reconciliation refused or failed; aborting schema migration" >&2
                return 1
            fi
            echo "OK: ledger numbering reconciliation applied"
            # reconcile as-found begin
            PRE_STOP_SCHEMA="$(schema_compatibility_metadata 2>/dev/null || true)"
            RECONCILE_PLANNED_SCHEMA=""
            # reconcile as-found end
        fi
    else
        if ! node "$TMP_DIR/scripts/repair-sync-outbox-v2.js" "$DB_PATH"; then
            return 1
        fi
        if ! node "$TMP_DIR/scripts/baseline-existing-db.js" "$DB_PATH" --migrations-dir "$migrations_dir"; then
            return 1
        fi
    fi
    if ! checkpoint_live_db; then
        return 1
    fi

    if ! record_pending_switch; then
        return 1
    fi
    migration_output="$TMP_DIR/migrate-cli-output.log"
    if node "$TMP_DIR/scripts/migrate-cli.js" "$DB_PATH" --backup-dir "$backup_dir" --migrations-dir "$migrations_dir" >"$migration_output" 2>&1; then
        cat "$migration_output"
        echo "[migrate] applied at $(deploy_time)"
        if ! migration_applied_count="$(node -e '
const fs = require("fs");
const output = fs.readFileSync(process.argv[1], "utf8");
const lines = output.split(/\r?\n/).filter((line) => line.startsWith("[migrate] applied: "));
if (lines.length !== 1) throw new Error("expected exactly one [migrate] applied line");
const applied = JSON.parse(lines[0].slice("[migrate] applied: ".length));
if (!Array.isArray(applied) || applied.some((version) => !Number.isInteger(version) || version < 0)) {
  throw new Error("[migrate] applied line did not contain a valid migration version array");
}
process.stdout.write(String(applied.length));
' "$migration_output")"; then
            echo "ERROR: could not safely parse the migration CLI applied list" >&2
            return 1
        fi
        case "$migration_applied_count" in
            ''|*[!0-9]*)
                echo "ERROR: migration CLI returned an invalid applied count: $migration_applied_count" >&2
                return 1
                ;;
        esac
        if [ "$migration_applied_count" -gt 0 ]; then
            DB_MIGRATION_COMMITTED=1
        else
            DB_MIGRATION_COMMITTED=0
        fi
        # osi-os stabilization program, PR-L / external consult Q1: verify the
        # post-migration ledger AND schema fingerprints agree with what main
        # expects, BEFORE flipping to the new flows payload or restarting
        # Node-RED. applyPending (above) validates each migration's checksum
        # as it applies it, but not the broader ledger-vs-manifest and
        # fingerprint-vs-live-schema agreement verifyHead checks; a ledger
        # that reconciled cleanly but a schema that still drifts from what
        # main's boot node expects must not proceed to a live restart.
        if ! node "$TMP_DIR/scripts/verify-head-cli.js" "$DB_PATH" --migrations-dir "$migrations_dir"; then
            echo "ERROR: verify-head-cli reported a non-ok ledger/schema-fingerprint state after migration; aborting before the payload flip" >&2
            return 1
        fi
        echo "OK: verify-head-cli confirmed the post-migration ledger and schema fingerprints"

        # The candidate command ledger was validated and staged earlier, but
        # must not replace the live pair until 0068 is committed.  Otherwise
        # an interrupted deploy can restart the old flows against a pre-0068
        # applied_commands table; legacy ACK/dedupe paths then either reference
        # missing columns or classify the legacy soil-depth command as a
        # protected WATERMARK command before its compatibility route runs.
        if ! activate_command_ledger_dependency; then
            echo "ERROR: command-ledger dependency activation failed after schema migration" >&2
            return 1
        fi

        if ! write_payload_compatibility "$DEPLOY_STAMP"; then
            echo "ERROR: could not record the new payload's schema compatibility; leaving services stopped" >&2
            node_red_restart_needed=0
            return 1
        fi

        # issue #222 / F4 (Uganda 2026-09-12): flip the staged payload BEFORE
        # restarting Node-RED. This restart used to run immediately after a
        # successful migration while the new flows.json was still only
        # staged (the flip was deferred to the later health-check block far
        # below) — so it ran the PREVIOUS release's boot node against the
        # JUST-migrated schema. On Uganda that boot node's unfenced `devices`
        # rebuild cascade-deleted all of `device_data`. Flipping first means
        # any restart from this point on always runs the migration-target
        # flows against the schema it was migrated for.
        if [ "$PAYLOAD_FLIPPED" != "1" ]; then
            echo "--- Activate paired flows+GUI payload before Node-RED restart ---"
            if [ ! -d "$PAYLOADS_ROOT/$DEPLOY_STAMP" ]; then
                echo "ERROR: staged paired payload is missing; leaving Node-RED stopped" >&2
                node_red_restart_needed=0
                return 1
            fi
            DEPLOY_ACTIVATION_ATTEMPTED=1
            if ! swap_call markActivated "$DEPLOY_STAMP" >/dev/null || \
               ! swap_call flipTo "$DEPLOY_STAMP" "$GUI_ROOT" "${SERVED_STAMP:-}" >/dev/null; then
                echo "ERROR: paired payload activation failed; leaving Node-RED stopped" >&2
                node_red_restart_needed=0
                return 1
            fi
            PAYLOAD_FLIPPED=1
            echo "OK: activated flows+GUI payloads/$DEPLOY_STAMP at $(deploy_time)"
            swap_call clearPendingSwitch "$DEPLOY_STAMP" >/dev/null 2>&1 || true
            # A switch ends any earlier hold; the health check decides below.
            swap_call writePayloadState "$DEPLOY_STAMP" unverified "switched in by this deploy; its health check is pending" deploy.sh >/dev/null || true
            apply_release_firmware_version "${DEPLOY_FIRMWARE_VERSION:-}"
        fi
        mark_node_red_log
        if ! restart_node_red; then
            return 1
        fi
        echo "OK"
        return 0
    else
        migration_rc=$?
    fi
    # schema decision end

    if [ "$migration_rc" = "3" ]; then
        hold_failed_restore "migration"
        cat "$migration_output"
        return 1
    fi
    cat "$migration_output"
    echo "ERROR: schema migration failed; Node-RED will be restarted before deploy exits" >&2
    return 1
}

# NEW-23: what can refuse because of the gateway's state is checked before
# the deploy's first change, so a refusal leaves the gateway as it found it.
# The checks below are read-only (the runner and the ledger installer go into
# the deploy's own $TMP_DIR); each late check they mirror stays where it is
# as a second line.
gateway_state_preflight() {
    echo "--- Gateway state preflight (read-only) ---"
    gsp_refuse() { echo "ERROR: $1; refusing before anything is changed" >&2; return 1; }
    if [ ! -e "$DB_PATH" ] && { [ -e "$DB_PATH-wal" ] || [ -e "$DB_PATH-shm" ] || [ -e "$DB_PATH-journal" ]; }; then
        gsp_refuse "$DB_PATH is missing but SQLite sidecar files exist; inspect $DB_DIR" || return 1
    fi
    if [ ! -x "$IRRIGATION_CLOCK_HOOK" ]; then
        [ -x "$IRRIGATION_SYSNTPD_INIT" ] || { gsp_refuse "the conditional irrigation clock hook requires executable $IRRIGATION_SYSNTPD_INIT"; return 1; }
        [ -x "$IRRIGATION_NTPD_HOTPLUG" ] || { gsp_refuse "the conditional irrigation clock hook requires executable $IRRIGATION_NTPD_HOTPLUG"; return 1; }
        "$IRRIGATION_SYSNTPD_INIT" enabled >/dev/null 2>&1 || { gsp_refuse "sysntpd is not enabled (the deploy does not enable it implicitly)"; return 1; }
        case "$("$IRRIGATION_UCI" -q get system.ntp.enabled 2>/dev/null || true)" in
            0|false|False|FALSE|off|OFF|no|NO) gsp_refuse "system.ntp.enabled is explicitly false"; return 1 ;;
        esac
    fi
    if ! { fetch "scripts/deploy-command-ledger-dependency.js" "$COMMAND_LEDGER_INSTALLER" && [ "$(file_sha256 "$COMMAND_LEDGER_INSTALLER")" = "$COMMAND_LEDGER_HELPER_SHA256" ]; }; then
        gsp_refuse "the command-ledger dependency installer did not arrive intact (SHA-256)" || return 1
    fi
    [ -e "$DB_PATH" ] || return 0
    fetch_migration_runner || { gsp_refuse "the migration runner could not be fetched and verified"; return 1; }
    # A repair_required ledger row whose checksum already matches the release
    # stops the migration runner, and nothing in the deploy clears it.
    gsp_repair="$(sqlite3 -readonly "$DB_PATH" "SELECT version || ':' || checksum FROM schema_migrations WHERE status='repair_required'" 2>/dev/null || true)"
    if [ -n "$gsp_repair" ] && printf '%s\n' "$gsp_repair" | node -e '
        const rows = require("fs").readFileSync(0, "utf8").split("\n").filter(Boolean);
        const manifest = require(process.argv[1]).readMigrationManifest(process.argv[2]);
        process.exit(rows.some((row) => { const [v, c] = row.split(":"); const e = manifest.find((m) => m.version === Number(v)); return e && e.checksum === c; }) ? 0 : 1);
    ' "$TMP_DIR/lib/osi-migrate/migrations-loader.js" "$migrations_dir"; then
        gsp_refuse "the migration ledger has a repair_required row whose checksum matches this release; clear it with the ledger reconciliation tool's --clear-repair-required (runbook, \"Foreign-numbered ledger recovery\")" || return 1
    fi
    # The rollback payload's schema record, when the served payload is a
    # complete pair that needs no capture (the late check's case).
    gsp_served="$(swap_call currentStamp 2>/dev/null || true)"
    if [ -n "$gsp_served" ] && swap_call verifyPair "$gsp_served" "$GUI_ROOT" >/dev/null 2>&1; then
        gsp_prev="$(swap_call rollbackTarget "$gsp_served" "$DEPLOY_STAMP" 2>/dev/null || true)"
        if [ -n "$gsp_prev" ] && ! swap_call compatibilityExists "$gsp_prev" >/dev/null 2>&1; then
            gsp_refuse "the retained payload $gsp_prev has no schema compatibility record" || return 1
        fi
    fi
    echo "OK: gateway state preflight passed"
}

# The late disk gate's decision, made before the first configuration change:
# after stale stages are cleared and this deploy's payload is staged, so df
# already counts both, and crediting only the pre-migration copies the prune
# will remove (migrate-cli.js --prune-plan: the same retention, newest
# MIGRATE_BACKUP_KEEP kept). The late gate stays as the race guard.
early_disk_check() {
    edc_backup="${MIGRATE_BACKUP_DIR:-/data/backups/migrate}"
    edc_at="$edc_backup"
    while [ ! -d "$edc_at" ] && [ "$edc_at" != / ]; do edc_at="$(dirname "$edc_at")"; done
    edc_db_kb=0
    for edc_file in "$DB_PATH" "$DB_PATH-wal"; do
        [ -e "$edc_file" ] && edc_db_kb=$((edc_db_kb + ($(ls -ln "$edc_file" | awk '{print $5}') + 1023) / 1024))
    done
    edc_need_kb=$((3 * edc_db_kb + ${MIGRATE_MIN_FREE_MARGIN_MB:-128} * 1024))
    edc_free_kb=0
    [ -z "${migrations_dir:-}" ] || edc_free_kb="$(node "$TMP_DIR/scripts/migrate-cli.js" "$DB_PATH" --backup-dir "$edc_backup" --migrations-dir "$migrations_dir" --prune-plan 2>/dev/null || echo 0)"
    case "$edc_free_kb" in ''|*[!0-9]*) edc_free_kb=0 ;; esac
    edc_avail_kb="$(df -k "$edc_at" 2>/dev/null | tail -1 | awk '{print $(NF-2)}')"
    case "$edc_avail_kb" in
        ''|*[!0-9]*) return 0 ;;
    esac
    if [ $((edc_avail_kb + edc_free_kb)) -lt "$edc_need_kb" ]; then
        echo "ERROR: insufficient disk for a safe schema migration on $edc_backup: need ~${edc_need_kb}KB, have ${edc_avail_kb}KB plus ${edc_free_kb}KB in pre-migration copies the prune removes; refusing before any configuration is changed" >&2
        echo "About $(((edc_need_kb - edc_avail_kb - edc_free_kb + 1023) / 1024)) MB are missing. Save older database copies ($DB_PATH.bak-*, /data/db/backups/*) on another computer, remove them here and run the deploy again" >&2
        return 1
    fi
}

echo "=== OSI OS Deploy ==="
echo "Source: $BASE"
check_command_ledger_hold

run_communication_preflight
run_native_sqlite3_preflight || exit 1

echo "--- Deploy payload swap helper ---"
fetch "scripts/deploy-payload-swap.js" "$SWAP_JS"
same_fs_or_die /srv/node-red "$PAYLOADS_ROOT"
# A damaged database is refused here, before anything on the gateway changes.
check_live_db_readonly || exit 1
gateway_state_preflight || exit 1
# Preflights use the private download. Only a restart or a new init needs
# the durable copy, so a later staging refusal must not publish it.
node --check "$SWAP_JS" || exit 1
swap_helper_installed=0
install_swap_helper() {
    local swap_stage
    [ "$swap_helper_installed" = 0 ] || return 0
    swap_stage="$(mktemp /srv/node-red/.payload-swap.js.osi-stage.XXXXXX)" || return 1
    if ! { cp "$SWAP_JS" "$swap_stage" && node --check < "$swap_stage" &&
           publish_boot_file "$swap_stage" /srv/node-red/.payload-swap.js 644; }; then
        rm -f "$swap_stage"
        echo "ERROR: could not keep the payload swap helper for node-red.init" >&2
        return 1
    fi
    swap_helper_installed=1
}
echo "OK"

# legacy capture preflight begin
# A directory cannot be replaced by a link in one rename, so a kill while
# flipTo() converts the image GUI or a pre-#603 module directory (and, with an
# older deploy.sh, a regular flows.json) leaves it beside its absent path; this
# moves it back, and removes what killed switches left, before the live state
# is read.
if ! resume_switch_report="$(swap_call resumeInterruptedSwitch "$GUI_ROOT")"; then
    echo "ERROR: could not finish an interrupted payload switch; refusing before any file is replaced" >&2
    exit 1
fi
[ -z "$resume_switch_report" ] || printf '%s\n' "$resume_switch_report"
# Runs before any live file is replaced, so a refusal leaves the gateway as it
# was. When the live flows and GUI are not one payload, it refuses a
# half-switched flows/GUI/module set and a legacy-capture marker whose capture
# no longer matches, and moves aside a marker whose capture is gone, so the
# capture block further down starts fresh.
if ! legacy_preflight_report="$(swap_call legacyCapturePreflight "/srv/node-red/flows.json" "$GUI_ROOT")"; then
    echo "ERROR: the live flows, GUI and helper modules cannot be kept as the rollback target; refusing before any file is replaced" >&2
    exit 1
fi
[ -z "$legacy_preflight_report" ] || printf '%s\n' "$legacy_preflight_report"
# legacy capture preflight end

# owed health check begin
# A deploy cut between its switch and its health check leaves the active
# payload unchecked. Unchecked is not failed: when that deploy migrated the
# database, it is the only code that matches it, and stopping it would stop
# the farm's irrigation for a reason nobody has observed. So this deploy
# first runs the check that was owed. It passes: the payload is healthy and a
# rollback target. It fails on a migrated database: Node-RED is held stopped
# with the one-line restore instruction (DD10). It fails on a database it did
# not migrate: the gateway returns to the newest healthy payload that fits.
if [ -f "$DB_PATH" ]; then
    owed_schema="$(schema_compatibility_metadata 2>/dev/null || true)"
else
    owed_schema=""
fi
owed_plan="$(swap_call owedCheckPlan "${owed_schema%%|*}" "${owed_schema#*|}" 2>/dev/null || true)"
if recovery_hold_present; then
    # The installed checker/init may predate this protocol on a first deploy.
    # Leave the owed pair untouched until the new checker and init are installed.
    echo "HELD: deferring owed health check ($owed_plan) until the retirement payload is installed; writers remain stopped"
elif [ -n "$owed_plan" ]; then
    install_swap_helper || exit 1
    owed_payload="${owed_plan%%|*}"
    owed_rest="${owed_plan#*|}"
    owed_migrated="${owed_rest%%|*}"
    owed_rest="${owed_rest#*|}"
    owed_fallback="${owed_rest%%|*}"
    owed_restore="${owed_rest#*|}"
    echo "--- Owed health check: payloads/$owed_payload was switched in by a deploy cut before its check ---"
    if run_owed_health_check && [ "$NODE_RED_START_VERDICT" = healthy ]; then
        swap_call markHealthy "$owed_payload" >/dev/null
        swap_call writePayloadState "$owed_payload" healthy "its owed health check passed" deploy.sh >/dev/null
        echo "OK: payloads/$owed_payload passed its owed health check"
    elif [ "$NODE_RED_START_VERDICT" = unverified ]; then
        # Not seen is not failed: it keeps running, and stays owed.
        swap_call writePayloadState "$owed_payload" unverified "its owed health check saw no failure but could not confirm the start: $NODE_RED_START_REASON" deploy.sh >/dev/null || true
        echo "WARN: payloads/$owed_payload stays active and unverified: $NODE_RED_START_REASON" >&2
    else
        echo "ALERT: payloads/$owed_payload failed its owed health check: $NODE_RED_START_REASON" >&2
        if [ "$owed_migrated" = "1" ] || [ -z "$owed_fallback" ]; then
            # The state goes first: node-red.init reads only the state file,
            # so a cut during the steps below still leaves a hold.
            swap_call writePayloadState "$owed_payload" held "its owed health check failed and only it matches the migrated database; see ${SWAP_ROOT:-/srv/node-red}/DEPLOY-HELD" deploy.sh >/dev/null || true
            swap_call markFailed "$owed_payload" "owed health check failed" >/dev/null || true
            hold_node_red_stopped || true
            # The restore command replaces the database: nothing may hold it open.
            hold_identityd_stopped || true
            owed_saved_deploy="${DEPLOY_STAMP:-}"
            owed_saved_prev="${PREV_STAMP:-}"
            DEPLOY_STAMP="$owed_payload"
            PREV_STAMP="$owed_restore"
            record_deploy_hold
            DEPLOY_STAMP="$owed_saved_deploy"
            PREV_STAMP="$owed_saved_prev"
            exit 1
        fi
        swap_call markFailed "$owed_payload" "owed health check failed" >/dev/null || true
        echo "WARN: payloads/$owed_payload failed its owed health check; returning to payloads/$owed_fallback, which fits the database" >&2
        # The owed check started Node-RED on the failed payload: stop it
        # before the links change under it. From the stop until the fallback
        # restarts, an exit is an incomplete recovery, not a refusal.
        DEPLOY_RECOVERY_INCOMPLETE=1
        if ! hold_node_red_stopped; then
            echo "ERROR: could not prove Node-RED stopped before returning to payloads/$owed_fallback; leaving payload links unchanged" >&2
            exit 1
        fi
        swap_call writePayloadState "$owed_fallback" healthy "payloads/$owed_payload failed its owed health check; returned to this payload" deploy.sh >/dev/null || true
        DEPLOY_SERVICE_STATE=unknown
        if ! swap_call flipTo "$owed_fallback" "$GUI_ROOT" >/dev/null || \
           ! swap_call verifyPair "$owed_fallback" "$GUI_ROOT" >/dev/null || \
           ! repair_health_start restart; then
            echo "ERROR: could not return to payloads/$owed_fallback; refusing the deploy" >&2
            exit 1
        fi
        DEPLOY_RECOVERY_INCOMPLETE=0
        swap_call writePayloadState "$owed_fallback" healthy "payloads/$owed_payload failed its owed health check; returned to this payload" deploy.sh >/dev/null || true
    fi
fi
# owed health check end

# stale stages begin
# A deploy that stopped before its switch (a refused retry, for example)
# leaves its staged payload behind, one more each time. Only payloads the
# deploy recorded "staged" and never switched to are removed: never the
# active or served payload, one a helper module links into, or one a pending
# switch names.
if stale_report="$(swap_call clearStaleStages "$DEPLOY_STAMP")"; then
    [ -z "$stale_report" ] || printf 'OK: %s\n' "$stale_report"
else
    echo "WARN: could not remove payloads staged by earlier deploys; the disk preflight counts them" >&2
fi
# stale stages end

DEPLOY_FIRMWARE_VERSION="$(read_release_firmware_version)"
capture_previous_firmware_version
if [ -n "$DEPLOY_FIRMWARE_VERSION" ]; then
    echo "Release version: $DEPLOY_FIRMWARE_VERSION (written to UCI when the new payload is activated)"
else
    echo "WARN: could not read the release version; osi-server.cloud.firmware_version will not be updated" >&2
fi

echo "--- flows.json + React GUI (staged payload; activation deferred to migration) ---"
STAGED_FLOWS="$TMP_DIR/flows.json"
fetch "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/flows.json" "$STAGED_FLOWS"
STAGED_GUI_ARCHIVE="$TMP_DIR/react_gui.tar.gz"
STAGED_GUI="$TMP_DIR/gui"
fetch "react_gui.tar.gz" "$TMP_DIR/react_gui.tar.gz"
fetch_required "GUI archive verifier" "scripts/deploy-archive.js" "$TMP_DIR/deploy-archive.js"
if [ "$(file_sha256 "$TMP_DIR/deploy-archive.js")" != "$DEPLOY_GUI_ARCHIVE_SHA256" ]; then
    echo "ERROR: GUI archive verifier digest mismatch; refusing before execution" >&2
    exit 1
fi
node "$TMP_DIR/deploy-archive.js" extract-gui "$STAGED_GUI_ARCHIVE" "$STAGED_GUI"
# Recorded "staged" before anything is copied in: a staged payload is no
# rollback target until its health check passes, also when a cut leaves it
# half copied. Staging comes before settings.js and every other change to
# the running gateway, so the switch preflight, the module digest check and
# the rollback target can refuse while nothing has changed; a refusal
# discards the stage.
DISCARD_STAGE_ON_EXIT=1
swap_call stagePayload "$DEPLOY_STAMP" "$STAGED_FLOWS" "$STAGED_GUI" staged >/dev/null
swap_call sealPristineFlows "$DEPLOY_STAMP" "$STAGED_FLOWS" >/dev/null
# The release each payload belongs to, for the HELD restore command, which
# puts osi-server.cloud.firmware_version back with the payload it returns to.
[ -z "${DEPLOY_FIRMWARE_VERSION:-}" ] || printf '%s\n' "$DEPLOY_FIRMWARE_VERSION" > "$PAYLOADS_ROOT/$DEPLOY_STAMP/release-version"
PREV_STAMP="$(swap_call currentStamp || true)"
if [ -z "$PREV_STAMP" ] && swap_call flowRecoveryHeld; then
    PREV_STAMP="$(swap_call activeStamp || true)"
fi
PREV_GUI_STAMP="$(swap_call guiStamp "$GUI_ROOT" || true)"
# legacy payload capture begin
if [ -n "${PREV_STAMP:-}" ] && [ ! -d "$GUI_ROOT" ]; then
    if swap_call verifyPair "$PREV_STAMP" >/dev/null; then
        # The payload the flows run from is complete; only the served GUI is
        # gone. Keep it as the rollback target: the switch links the GUI again.
        echo "WARN: $GUI_ROOT is missing; payloads/$PREV_STAMP is complete and stays the rollback target, and the switch restores the GUI link"
        PREV_GUI_STAMP="$PREV_STAMP"
    else
        echo "WARN: existing flows have no GUI directory; skipping retained-pair capture"
        PREV_STAMP=""
        PREV_GUI_STAMP=""
    fi
fi
if { [ -z "${PREV_STAMP:-}" ] || [ "$PREV_GUI_STAMP" != "$PREV_STAMP" ]; } && [ -f /srv/node-red/flows.json ] && [ -d "$GUI_ROOT" ]; then
    if PREV_LEGACY_STAMP="$(swap_call legacyCaptureStamp "/srv/node-red/flows.json" "$GUI_ROOT")"; then
        if [ -n "$PREV_LEGACY_STAMP" ]; then
            PREV_STAMP="$PREV_LEGACY_STAMP"
            PREV_CAPTURED=0
            echo "OK: reused immutable legacy flows+GUI capture payloads/$PREV_STAMP"
        else
            PREV_STAMP="${DEPLOY_STAMP}-previous"
            swap_call captureExisting "$PREV_STAMP" "/srv/node-red/flows.json" "$GUI_ROOT" >/dev/null
            PREV_CAPTURED=1
            [ "${FW_PREV_SET:-0}" != 1 ] || printf '%s\n' "$FW_PREV" > "$PAYLOADS_ROOT/$PREV_STAMP/release-version"
            echo "OK: captured existing flows+GUI pair as payloads/$PREV_STAMP"
        fi
    else
        echo "ERROR: legacy flows+GUI evidence is missing or changed; refusing recapture" >&2
        exit 1
    fi
fi
# legacy payload capture end
if [ -n "${PREV_STAMP:-}" ]; then
    swap_call captureGui "$PREV_STAMP" "$GUI_ROOT" >/dev/null
fi
# legacy capture compatibility begin
# A capture's schema record is written now, before anything is configured, so
# a deploy that stops later (a failed download) leaves a capture the retry can
# use. A capture an earlier attempt left without its record is completed only
# while its bytes still match the live files (legacyCaptureStamp) and no
# migration attempt is recorded: every deploy that migrates writes the record
# first and leaves a pending-switch record. A migration run by hand outside
# the deploy is not covered.
if [ -n "${PREV_STAMP:-}" ] && ! swap_call compatibilityExists "$PREV_STAMP" >/dev/null 2>&1; then
    if [ "${PREV_CAPTURED:-0}" != 1 ] && [ "$PREV_STAMP" = "${PREV_LEGACY_STAMP:-}" ]; then
        if lcc_pending="$(swap_call pendingSwitchFiles 2>/dev/null)" && [ -n "$lcc_pending" ]; then
            echo "ERROR: the legacy capture payloads/$PREV_STAMP has no schema record and a migration attempt is recorded; refusing before anything is changed. The attempt's record: $lcc_pending." >&2
            echo "Keep that record and the capture as they are. The record does not show whether the database was migrated: a second attempt starts from a database an earlier one migrated. The gateway's owner must establish the schema the served flows ran on from offline evidence from before the first migration attempt, bound to those files independently of the live database; the live ledger is no such evidence, and a hold stays in force." >&2
            exit 1
        fi
        PREV_CAPTURED=1
        echo "OK: completing the schema record of the legacy capture payloads/$PREV_STAMP (its files still match the live ones)"
    fi
    if [ "${PREV_CAPTURED:-0}" = 1 ] && [ -f "$DB_PATH" ] && ! write_payload_compatibility "$PREV_STAMP"; then
        echo "ERROR: could not record the schema of payloads/$PREV_STAMP; refusing before anything is changed" >&2
        exit 1
    fi
fi
# legacy capture compatibility end
echo "OK: staged paired payloads/$DEPLOY_STAMP (current: ${PREV_STAMP:-none}; activation deferred)"

fetch_required "osi-chirpstack-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-chirpstack-helper/package.json" \
    "$MODULE_STAGE/osi-chirpstack-helper/package.json"

fetch_required "osi-chirpstack-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-chirpstack-helper/index.js" \
    "$MODULE_STAGE/osi-chirpstack-helper/index.js"

fetch_required "osi-db-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-db-helper/package.json" \
    "$MODULE_STAGE/osi-db-helper/package.json"

fetch_required "osi-db-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-db-helper/index.js" \
    "$MODULE_STAGE/osi-db-helper/index.js"

fetch_required "osi-db-helper startup.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-db-helper/startup.js" \
    "$MODULE_STAGE/osi-db-helper/startup.js"

fetch_required "osi-db-helper sqlite-driver.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-db-helper/sqlite-driver.js" \
    "$MODULE_STAGE/osi-db-helper/sqlite-driver.js"

fetch_required "osi-health-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-health-helper/package.json" \
    "$MODULE_STAGE/osi-health-helper/package.json"

fetch_required "osi-health-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-health-helper/index.js" \
    "$MODULE_STAGE/osi-health-helper/index.js"

fetch_required "osi-dendro-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-dendro-helper/package.json" \
    "$MODULE_STAGE/osi-dendro-helper/package.json"

fetch_required "osi-dendro-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-dendro-helper/index.js" \
    "$MODULE_STAGE/osi-dendro-helper/index.js"

fetch_required "osi-local-password-reset package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-local-password-reset/package.json" \
    "$MODULE_STAGE/osi-local-password-reset/package.json"

fetch_required "osi-local-password-reset index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-local-password-reset/index.js" \
    "$MODULE_STAGE/osi-local-password-reset/index.js"

fetch_required "osi-daily-scheduler package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-daily-scheduler/package.json" \
    "$MODULE_STAGE/osi-daily-scheduler/package.json"

fetch_required "osi-daily-scheduler index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-daily-scheduler/index.js" \
    "$MODULE_STAGE/osi-daily-scheduler/index.js"

fetch_required "osi-daily-scheduler queries.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-daily-scheduler/queries.js" \
    "$MODULE_STAGE/osi-daily-scheduler/queries.js"

fetch_required "osi-daily-scheduler decision.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-daily-scheduler/decision.js" \
    "$MODULE_STAGE/osi-daily-scheduler/decision.js"

fetch_required "osi-daily-scheduler preflight.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-daily-scheduler/preflight.js" \
    "$MODULE_STAGE/osi-daily-scheduler/preflight.js"

fetch_required "osi-daily-scheduler schedule-save.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-daily-scheduler/schedule-save.js" \
    "$MODULE_STAGE/osi-daily-scheduler/schedule-save.js"

fetch_required "osi-scheduler-mean-query package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-scheduler-mean-query/package.json" \
    "$MODULE_STAGE/osi-scheduler-mean-query/package.json"

fetch_required "osi-scheduler-mean-query index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-scheduler-mean-query/index.js" \
    "$MODULE_STAGE/osi-scheduler-mean-query/index.js"

fetch_required "osi-scope-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-scope-helper/package.json" \
    "$MODULE_STAGE/osi-scope-helper/package.json"

fetch_required "osi-scope-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-scope-helper/index.js" \
    "$MODULE_STAGE/osi-scope-helper/index.js"

fetch_required "osi-rejection-recovery package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-rejection-recovery/package.json" \
    "$MODULE_STAGE/osi-rejection-recovery/package.json"

fetch_required "osi-rejection-recovery index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-rejection-recovery/index.js" \
    "$MODULE_STAGE/osi-rejection-recovery/index.js"

fetch_required "osi-scoped-access-commands package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-scoped-access-commands/package.json" \
    "$MODULE_STAGE/osi-scoped-access-commands/package.json"

fetch_required "osi-scoped-access-commands index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-scoped-access-commands/index.js" \
    "$MODULE_STAGE/osi-scoped-access-commands/index.js"

fetch_required "osi-dendro-analytics package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-dendro-analytics/package.json" \
    "$MODULE_STAGE/osi-dendro-analytics/package.json"

fetch_required "osi-dendro-analytics index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-dendro-analytics/index.js" \
    "$MODULE_STAGE/osi-dendro-analytics/index.js"

fetch_required "osi-dendro-analytics weather-inputs.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-dendro-analytics/weather-inputs.js" \
    "$MODULE_STAGE/osi-dendro-analytics/weather-inputs.js"

fetch_required "osi-zone-env package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-zone-env/package.json" \
    "$MODULE_STAGE/osi-zone-env/package.json"

fetch_required "osi-zone-env index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-zone-env/index.js" \
    "$MODULE_STAGE/osi-zone-env/index.js"

fetch_required "osi-zone-env http-facade.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-zone-env/http-facade.js" \
    "$MODULE_STAGE/osi-zone-env/http-facade.js"

fetch_required "osi-zone-env run-projection.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-zone-env/run-projection.js" \
    "$MODULE_STAGE/osi-zone-env/run-projection.js"

fetch_required "osi-weather-provider package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-weather-provider/package.json" \
    "$MODULE_STAGE/osi-weather-provider/package.json"

fetch_required "osi-weather-provider index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-weather-provider/index.js" \
    "$MODULE_STAGE/osi-weather-provider/index.js"

fetch_required "osi-crop-kc package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-crop-kc/package.json" \
    "$MODULE_STAGE/osi-crop-kc/package.json"

fetch_required "osi-crop-kc index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-crop-kc/index.js" \
    "$MODULE_STAGE/osi-crop-kc/index.js"

fetch_required "osi-crop-kc crop-kc.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-crop-kc/crop-kc.json" \
    "$MODULE_STAGE/osi-crop-kc/crop-kc.json"

fetch_required "osi-station-hours package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-station-hours/package.json" \
    "$MODULE_STAGE/osi-station-hours/package.json"

fetch_required "osi-station-hours index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-station-hours/index.js" \
    "$MODULE_STAGE/osi-station-hours/index.js"

fetch_required "osi-rain package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-rain/package.json" \
    "$MODULE_STAGE/osi-rain/package.json"

fetch_required "osi-rain index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-rain/index.js" \
    "$MODULE_STAGE/osi-rain/index.js"

fetch_required "osi-agronomy-daily package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-agronomy-daily/package.json" \
    "$MODULE_STAGE/osi-agronomy-daily/package.json"

fetch_required "osi-agronomy-daily index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-agronomy-daily/index.js" \
    "$MODULE_STAGE/osi-agronomy-daily/index.js"

fetch_required "osi-agronomy-daily et0.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-agronomy-daily/et0.js" \
    "$MODULE_STAGE/osi-agronomy-daily/et0.js"

fetch_required "osi-history-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-helper/package.json" \
    "$MODULE_STAGE/osi-history-helper/package.json"

fetch_required "osi-matric-potential package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-matric-potential/package.json" \
    "$MODULE_STAGE/osi-matric-potential/package.json"

fetch_required "osi-matric-potential index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-matric-potential/index.js" \
    "$MODULE_STAGE/osi-matric-potential/index.js"

fetch_required "osi-history-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-helper/index.js" \
    "$MODULE_STAGE/osi-history-helper/index.js"

fetch_required "osi-history-helper analysis.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-helper/analysis.js" \
    "$MODULE_STAGE/osi-history-helper/analysis.js"

fetch_required "osi-history-helper analysis-sources.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-helper/analysis-sources.js" \
    "$MODULE_STAGE/osi-history-helper/analysis-sources.js"

fetch_required "osi-history-helper device-sources.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-helper/device-sources.js" \
    "$MODULE_STAGE/osi-history-helper/device-sources.js"

fetch_required "osi-history-router package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-router/package.json" \
    "$MODULE_STAGE/osi-history-router/package.json"

fetch_required "osi-history-router index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-router/index.js" \
    "$MODULE_STAGE/osi-history-router/index.js"

fetch_required "osi-journal package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/package.json" \
    "$MODULE_STAGE/osi-journal/package.json"

fetch_required "osi-journal index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/index.js" \
    "$MODULE_STAGE/osi-journal/index.js"

fetch_required "osi-journal catalog.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/catalog.js" \
    "$MODULE_STAGE/osi-journal/catalog.js"

fetch_required "osi-journal definition.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/definition.js" \
    "$MODULE_STAGE/osi-journal/definition.js"

fetch_required "osi-journal units.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/units.js" \
    "$MODULE_STAGE/osi-journal/units.js"

fetch_required "osi-journal unit-family.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/unit-family.js" \
    "$MODULE_STAGE/osi-journal/unit-family.js"

fetch_required "osi-journal cascade.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/cascade.js" \
    "$MODULE_STAGE/osi-journal/cascade.js"

fetch_required "osi-journal aggregate.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/aggregate.js" \
    "$MODULE_STAGE/osi-journal/aggregate.js"

fetch_required "osi-journal context.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/context.js" \
    "$MODULE_STAGE/osi-journal/context.js"

fetch_required "osi-journal lifecycle.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/lifecycle.js" \
    "$MODULE_STAGE/osi-journal/lifecycle.js"

fetch_required "osi-journal api.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/api.js" \
    "$MODULE_STAGE/osi-journal/api.js"

fetch_required "osi-journal commands.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal/commands.js" \
    "$MODULE_STAGE/osi-journal/commands.js"

# osi-module-defaults declares the four switchable gateway modules (key, GUI
# field, shipped default) that both osi-journal-replication and
# osi-system-settings require. Fetched before them so a half-applied deploy
# cannot leave a consumer requiring a file that is not there yet.
fetch_required "osi-module-defaults package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-module-defaults/package.json" \
    "$MODULE_STAGE/osi-module-defaults/package.json"

fetch_required "osi-module-defaults index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-module-defaults/index.js" \
    "$MODULE_STAGE/osi-module-defaults/index.js"

fetch_required "osi-journal-replication package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal-replication/package.json" \
    "$MODULE_STAGE/osi-journal-replication/package.json"

fetch_required "osi-journal-replication index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal-replication/index.js" \
    "$MODULE_STAGE/osi-journal-replication/index.js"

fetch_required "osi-journal-replication canonicalization.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-journal-replication/canonicalization.js" \
    "$MODULE_STAGE/osi-journal-replication/canonicalization.js"

fetch_required "osi-zone-commands package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-zone-commands/package.json" \
    "$MODULE_STAGE/osi-zone-commands/package.json"

fetch_required "osi-zone-commands index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-zone-commands/index.js" \
    "$MODULE_STAGE/osi-zone-commands/index.js"

fetch_required "osi-device-commands package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-device-commands/package.json" \
    "$MODULE_STAGE/osi-device-commands/package.json"

fetch_required "osi-device-commands index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-device-commands/index.js" \
    "$MODULE_STAGE/osi-device-commands/index.js"

fetch_required "osi-device-commands weather.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-device-commands/weather.js" \
    "$MODULE_STAGE/osi-device-commands/weather.js"

fetch_required "osi-entity-name package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-entity-name/package.json" \
    "$MODULE_STAGE/osi-entity-name/package.json"

fetch_required "osi-entity-name index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-entity-name/index.js" \
    "$MODULE_STAGE/osi-entity-name/index.js"

fetch_required "osi-entity-name commands.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-entity-name/commands.js" \
    "$MODULE_STAGE/osi-entity-name/commands.js"

fetch_required "osi-radio-helper chirpstack.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-radio-helper/chirpstack.js" \
    "$MODULE_STAGE/osi-radio-helper/chirpstack.js"

fetch_required "osi-radio-helper fieldtester.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-radio-helper/fieldtester.js" \
    "$MODULE_STAGE/osi-radio-helper/fieldtester.js"

fetch_required "osi-radio-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-radio-helper/index.js" \
    "$MODULE_STAGE/osi-radio-helper/index.js"

fetch_required "osi-radio-helper migrations/0001__radio_store.sql" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-radio-helper/migrations/0001__radio_store.sql" \
    "$MODULE_STAGE/osi-radio-helper/migrations/0001__radio_store.sql"

fetch_required "osi-radio-helper migrations/0002__radio_store_ledger.sql" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-radio-helper/migrations/0002__radio_store_ledger.sql" \
    "$MODULE_STAGE/osi-radio-helper/migrations/0002__radio_store_ledger.sql"

fetch_required "osi-radio-helper normalize.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-radio-helper/normalize.js" \
    "$MODULE_STAGE/osi-radio-helper/normalize.js"

fetch_required "osi-network-api package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-network-api/package.json" \
    "$MODULE_STAGE/osi-network-api/package.json"

fetch_required "osi-network-api index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-network-api/index.js" \
    "$MODULE_STAGE/osi-network-api/index.js"

fetch_required "osi-radio-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-radio-helper/package.json" \
    "$MODULE_STAGE/osi-radio-helper/package.json"

fetch_required "osi-radio-helper store.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-radio-helper/store.js" \
    "$MODULE_STAGE/osi-radio-helper/store.js"

fetch_required "osi-installation-location-helper commands.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-installation-location-helper/commands.js" \
    "$MODULE_STAGE/osi-installation-location-helper/commands.js"

fetch_required "osi-installation-location-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-installation-location-helper/package.json" \
    "$MODULE_STAGE/osi-installation-location-helper/package.json"

fetch_required "osi-installation-location-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-installation-location-helper/index.js" \
    "$MODULE_STAGE/osi-installation-location-helper/index.js"

fetch_required "osi-history-sync-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-sync-helper/package.json" \
    "$MODULE_STAGE/osi-history-sync-helper/package.json"

fetch_required "osi-history-sync-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-history-sync-helper/index.js" \
    "$MODULE_STAGE/osi-history-sync-helper/index.js"

fetch_required "osi-installation-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-installation-helper/package.json" \
    "$MODULE_STAGE/osi-installation-helper/package.json"

fetch_required "osi-installation-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-installation-helper/index.js" \
    "$MODULE_STAGE/osi-installation-helper/index.js"

fetch_required "osi-chameleon-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-chameleon-helper/package.json" \
    "$MODULE_STAGE/osi-chameleon-helper/package.json"

fetch_required "osi-chameleon-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-chameleon-helper/index.js" \
    "$MODULE_STAGE/osi-chameleon-helper/index.js"

fetch_required "osi-cloud-http package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-cloud-http/package.json" \
    "$MODULE_STAGE/osi-cloud-http/package.json"

fetch_required "osi-cloud-http index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-cloud-http/index.js" \
    "$MODULE_STAGE/osi-cloud-http/index.js"

fetch_required "osi-lib package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-lib/package.json" \
    "$MODULE_STAGE/osi-lib/package.json"

fetch_required "osi-lib index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-lib/index.js" \
    "$MODULE_STAGE/osi-lib/index.js"

fetch_required "osi-device-writer package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-device-writer/package.json" \
    "$MODULE_STAGE/osi-device-writer/package.json"

fetch_required "osi-device-writer index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-device-writer/index.js" \
    "$MODULE_STAGE/osi-device-writer/index.js"

fetch_required "osi-lsn50-normalize package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-lsn50-normalize/package.json" \
    "$MODULE_STAGE/osi-lsn50-normalize/package.json"

fetch_required "osi-lsn50-normalize index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-lsn50-normalize/index.js" \
    "$MODULE_STAGE/osi-lsn50-normalize/index.js"

fetch_required "osi-clover-soil package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-clover-soil/package.json" \
    "$MODULE_STAGE/osi-clover-soil/package.json"

fetch_required "osi-clover-soil index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-clover-soil/index.js" \
    "$MODULE_STAGE/osi-clover-soil/index.js"

fetch_required "osi-tektelic-ingest package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-tektelic-ingest/package.json" \
    "$MODULE_STAGE/osi-tektelic-ingest/package.json"

fetch_required "osi-tektelic-ingest index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-tektelic-ingest/index.js" \
    "$MODULE_STAGE/osi-tektelic-ingest/index.js"

fetch_required "osi-watermark-helper package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-watermark-helper/package.json" \
    "$MODULE_STAGE/osi-watermark-helper/package.json"

fetch_required "osi-watermark-helper index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-watermark-helper/index.js" \
    "$MODULE_STAGE/osi-watermark-helper/index.js"

# The command receiver is a dependency of the capabilities the staged flows
# advertise. It is part of the payload's module set, so the flip that
# activates those flows activates it with them.
fetch_required "osi-watermark-helper commands.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-watermark-helper/commands.js" \
    "$MODULE_STAGE/osi-watermark-helper/commands.js"

fetch_required "osi-watermark-helper conversion.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-watermark-helper/conversion.js" \
    "$MODULE_STAGE/osi-watermark-helper/conversion.js"

fetch_required "osi-watermark-helper calibration.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-watermark-helper/calibration.js" \
    "$MODULE_STAGE/osi-watermark-helper/calibration.js"

fetch_required "osi-watermark-helper ingest.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-watermark-helper/ingest.js" \
    "$MODULE_STAGE/osi-watermark-helper/ingest.js"

fetch_required "osi-uc512-normalize package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-uc512-normalize/package.json" \
    "$MODULE_STAGE/osi-uc512-normalize/package.json"

fetch_required "osi-uc512-normalize index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-uc512-normalize/index.js" \
    "$MODULE_STAGE/osi-uc512-normalize/index.js"

fetch_required "osi-uplink-dedup-guard package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-uplink-dedup-guard/package.json" \
    "$MODULE_STAGE/osi-uplink-dedup-guard/package.json"

fetch_required "osi-uplink-dedup-guard index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-uplink-dedup-guard/index.js" \
    "$MODULE_STAGE/osi-uplink-dedup-guard/index.js"

fetch_required "osi-uplink-dedup-guard durable.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-uplink-dedup-guard/durable.js" \
    "$MODULE_STAGE/osi-uplink-dedup-guard/durable.js"

fetch_required "osi-sdi12-normalize package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-normalize/package.json" \
    "$MODULE_STAGE/osi-sdi12-normalize/package.json"

fetch_required "osi-sdi12-normalize index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-normalize/index.js" \
    "$MODULE_STAGE/osi-sdi12-normalize/index.js"

fetch_required "osi-sdi12-normalize configuration.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-normalize/configuration.js" \
    "$MODULE_STAGE/osi-sdi12-normalize/configuration.js"

fetch_required "osi-sdi12-recipe package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-recipe/package.json" \
    "$MODULE_STAGE/osi-sdi12-recipe/package.json"

fetch_required "osi-sdi12-recipe index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-recipe/index.js" \
    "$MODULE_STAGE/osi-sdi12-recipe/index.js"

fetch_required "osi-sdi12-normalize tensiomark-live.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-normalize/tensiomark-live.js" \
    "$MODULE_STAGE/osi-sdi12-normalize/tensiomark-live.js"

fetch_required "osi-sdi12-commissioning tensiomark.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-commissioning/tensiomark.js" \
    "$MODULE_STAGE/osi-sdi12-commissioning/tensiomark.js"

fetch_required "osi-sdi12-commissioning config-handler.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-commissioning/config-handler.js" \
    "$MODULE_STAGE/osi-sdi12-commissioning/config-handler.js"

fetch_required "osi-sdi12-commissioning write-handler.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-commissioning/write-handler.js" \
    "$MODULE_STAGE/osi-sdi12-commissioning/write-handler.js"

fetch_required "osi-sdi12-commissioning gate-handler.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-commissioning/gate-handler.js" \
    "$MODULE_STAGE/osi-sdi12-commissioning/gate-handler.js"

fetch_required "osi-sdi12-commissioning identify-handler.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-commissioning/identify-handler.js" \
    "$MODULE_STAGE/osi-sdi12-commissioning/identify-handler.js"

fetch_required "osi-sdi12-commissioning package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-commissioning/package.json" \
    "$MODULE_STAGE/osi-sdi12-commissioning/package.json"

fetch_required "osi-sdi12-commissioning index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-commissioning/index.js" \
    "$MODULE_STAGE/osi-sdi12-commissioning/index.js"

fetch_required "osi-sdi12-archive package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-archive/package.json" \
    "$MODULE_STAGE/osi-sdi12-archive/package.json"

fetch_required "osi-sdi12-archive index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-archive/index.js" \
    "$MODULE_STAGE/osi-sdi12-archive/index.js"

fetch_required "osi-sdi12-reassemble package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-reassemble/package.json" \
    "$MODULE_STAGE/osi-sdi12-reassemble/package.json"

fetch_required "osi-sdi12-reassemble index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-sdi12-reassemble/index.js" \
    "$MODULE_STAGE/osi-sdi12-reassemble/index.js"

fetch_required "osi-irrigation-policy package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/package.json" \
    "$MODULE_STAGE/osi-irrigation-policy/package.json"

fetch_required "osi-irrigation-policy index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/index.js" \
    "$MODULE_STAGE/osi-irrigation-policy/index.js"

fetch_required "osi-irrigation-policy api.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/api.js" \
    "$MODULE_STAGE/osi-irrigation-policy/api.js"

fetch_required "osi-irrigation-policy lifecycle.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/lifecycle.js" \
    "$MODULE_STAGE/osi-irrigation-policy/lifecycle.js"

fetch_required "osi-irrigation-policy routes.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/routes.js" \
    "$MODULE_STAGE/osi-irrigation-policy/routes.js"

fetch_required "osi-irrigation-policy worker.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/worker.js" \
    "$MODULE_STAGE/osi-irrigation-policy/worker.js"

fetch_required "osi-irrigation-policy clock.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/clock.js" \
    "$MODULE_STAGE/osi-irrigation-policy/clock.js"

fetch_required "osi-irrigation-policy clock-bounds.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/clock-bounds.js" \
    "$MODULE_STAGE/osi-irrigation-policy/clock-bounds.js"

fetch_required "osi-irrigation-policy evaluate.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/evaluate.js" \
    "$MODULE_STAGE/osi-irrigation-policy/evaluate.js"

fetch_required "osi-irrigation-policy model.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/model.js" \
    "$MODULE_STAGE/osi-irrigation-policy/model.js"

fetch_required "osi-irrigation-policy observations.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/observations.js" \
    "$MODULE_STAGE/osi-irrigation-policy/observations.js"

fetch_required "osi-irrigation-policy occurrences.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/occurrences.js" \
    "$MODULE_STAGE/osi-irrigation-policy/occurrences.js"

fetch_required "osi-irrigation-policy replication.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/replication.js" \
    "$MODULE_STAGE/osi-irrigation-policy/replication.js"

fetch_required "osi-irrigation-policy store.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/store.js" \
    "$MODULE_STAGE/osi-irrigation-policy/store.js"

fetch_required "osi-irrigation-policy timestamps.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-irrigation-policy/timestamps.js" \
    "$MODULE_STAGE/osi-irrigation-policy/timestamps.js"

fetch_required "osi-valve-control package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/package.json" \
    "$MODULE_STAGE/osi-valve-control/package.json"

fetch_required "osi-valve-control index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/index.js" \
    "$MODULE_STAGE/osi-valve-control/index.js"

fetch_required "osi-valve-control plan.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/plan.js" \
    "$MODULE_STAGE/osi-valve-control/plan.js"

fetch_required "osi-valve-control ack.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/ack.js" \
    "$MODULE_STAGE/osi-valve-control/ack.js"

fetch_required "osi-valve-control store.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/store.js" \
    "$MODULE_STAGE/osi-valve-control/store.js"

fetch_required "osi-valve-control push.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/push.js" \
    "$MODULE_STAGE/osi-valve-control/push.js"

fetch_required "osi-valve-control api.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/api.js" \
    "$MODULE_STAGE/osi-valve-control/api.js"

fetch_required "osi-valve-control workers.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/workers.js" \
    "$MODULE_STAGE/osi-valve-control/workers.js"

# index.js require()s this at module load, so a gateway without it fails to load
# osi-valve-control ENTIRELY -- schedules, pushes and ACKs, not just the cloud
# commands it serves. verify-helper-registration.js does not catch intra-module
# files, only whole modules.
fetch_required "osi-valve-control cloud-commands.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/cloud-commands.js" \
    "$MODULE_STAGE/osi-valve-control/cloud-commands.js"

# cloud-commands.js require()s this at module load (CANCEL_VALVE_ACTUATION applier), and
# the "Cancel STREGA Actuation" HTTP route delegates to it too -- same missing-file failure
# mode as cloud-commands.js above.
fetch_required "osi-valve-control cancel.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/cancel.js" \
    "$MODULE_STAGE/osi-valve-control/cancel.js"

# index.js require()s this at module load too -- same missing-file failure mode as
# cloud-commands.js and cancel.js above: a gateway without it fails to load
# osi-valve-control ENTIRELY.
fetch_required "osi-valve-control runtime.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/runtime.js" \
    "$MODULE_STAGE/osi-valve-control/runtime.js"

# index.js require()s this at module load as well (the device-unclaim plan clearing, F104)
# -- same missing-file failure mode again. Without it a gateway keeps the old behaviour of
# leaving an unclaimed valve's weekly plan running inside the valve, but only after failing
# to load osi-valve-control at all.
fetch_required "osi-valve-control unclaim.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/unclaim.js" \
    "$MODULE_STAGE/osi-valve-control/unclaim.js"

fetch_required "osi-valve-control dispatch.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/dispatch.js" \
    "$MODULE_STAGE/osi-valve-control/dispatch.js"

# index.js exposes the shared STREGA claim transaction seam used by both local
# and cloud REGISTER_DEVICE adapters. Without this module the helper package
# fails to load at startup, leaving both registration paths unavailable.
fetch_required "osi-valve-control claim.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/claim.js" \
    "$MODULE_STAGE/osi-valve-control/claim.js"

fetch_required "osi-valve-control effects.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/effects.js" \
    "$MODULE_STAGE/osi-valve-control/effects.js"

fetch_required "osi-valve-control live-authorize.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/live-authorize.js" \
    "$MODULE_STAGE/osi-valve-control/live-authorize.js"

fetch_required "osi-valve-control live-telemetry.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/live-telemetry.js" \
    "$MODULE_STAGE/osi-valve-control/live-telemetry.js"

fetch_required "osi-valve-control live-transport.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/live-transport.js" \
    "$MODULE_STAGE/osi-valve-control/live-transport.js"

fetch_required "osi-valve-control live-wrappers.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/live-wrappers.js" \
    "$MODULE_STAGE/osi-valve-control/live-wrappers.js"

# Stage X2 compatibility files alongside index.js; direct calls load them lazily.
fetch_required "osi-valve-control command-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/command-ingress.js" \
    "$MODULE_STAGE/osi-valve-control/command-ingress.js"

fetch_required "osi-valve-control command-routing.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/command-routing.js" \
    "$MODULE_STAGE/osi-valve-control/command-routing.js"

fetch_required "osi-valve-control manual-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/manual-ingress.js" \
    "$MODULE_STAGE/osi-valve-control/manual-ingress.js"

fetch_required "osi-valve-control cancel-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/cancel-ingress.js" \
    "$MODULE_STAGE/osi-valve-control/cancel-ingress.js"

fetch_required "osi-valve-control service-interval-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/service-interval-ingress.js" \
    "$MODULE_STAGE/osi-valve-control/service-interval-ingress.js"

fetch_required "osi-valve-control service-model-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/service-model-ingress.js" \
    "$MODULE_STAGE/osi-valve-control/service-model-ingress.js"

fetch_required "osi-valve-control service-timed-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/service-timed-ingress.js" \
    "$MODULE_STAGE/osi-valve-control/service-timed-ingress.js"

fetch_required "osi-valve-control service-magnet-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/service-magnet-ingress.js" \
    "$MODULE_STAGE/osi-valve-control/service-magnet-ingress.js"

fetch_required "osi-valve-control service-partial-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/service-partial-ingress.js" \
    "$MODULE_STAGE/osi-valve-control/service-partial-ingress.js"

fetch_required "osi-valve-control service-flush-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/service-flush-ingress.js" \
    "$MODULE_STAGE/osi-valve-control/service-flush-ingress.js"

fetch_required "osi-valve-control run-log-adapters.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-valve-control/run-log-adapters.js" \
    "$MODULE_STAGE/osi-valve-control/run-log-adapters.js"

# Independent command ingress must remain available when valve-control is quarantined.
fetch_required "osi-command-ingress package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/package.json" \
    "$MODULE_STAGE/osi-command-ingress/package.json"

fetch_required "osi-command-ingress index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/index.js" \
    "$MODULE_STAGE/osi-command-ingress/index.js"

fetch_required "osi-command-ingress command-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/command-ingress.js" \
    "$MODULE_STAGE/osi-command-ingress/command-ingress.js"

fetch_required "osi-command-ingress command-routing.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/command-routing.js" \
    "$MODULE_STAGE/osi-command-ingress/command-routing.js"

fetch_required "osi-command-ingress manual-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/manual-ingress.js" \
    "$MODULE_STAGE/osi-command-ingress/manual-ingress.js"

fetch_required "osi-command-ingress cancel-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/cancel-ingress.js" \
    "$MODULE_STAGE/osi-command-ingress/cancel-ingress.js"

fetch_required "osi-command-ingress service-interval-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/service-interval-ingress.js" \
    "$MODULE_STAGE/osi-command-ingress/service-interval-ingress.js"

fetch_required "osi-command-ingress service-model-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/service-model-ingress.js" \
    "$MODULE_STAGE/osi-command-ingress/service-model-ingress.js"

fetch_required "osi-command-ingress service-timed-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/service-timed-ingress.js" \
    "$MODULE_STAGE/osi-command-ingress/service-timed-ingress.js"

fetch_required "osi-command-ingress service-magnet-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/service-magnet-ingress.js" \
    "$MODULE_STAGE/osi-command-ingress/service-magnet-ingress.js"

fetch_required "osi-command-ingress service-partial-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/service-partial-ingress.js" \
    "$MODULE_STAGE/osi-command-ingress/service-partial-ingress.js"

fetch_required "osi-command-ingress service-flush-ingress.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/service-flush-ingress.js" \
    "$MODULE_STAGE/osi-command-ingress/service-flush-ingress.js"

fetch_required "osi-command-ingress run-log-adapters.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-command-ingress/run-log-adapters.js" \
    "$MODULE_STAGE/osi-command-ingress/run-log-adapters.js"

fetch_required "osi-system-settings package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-system-settings/package.json" \
    "$MODULE_STAGE/osi-system-settings/package.json"

fetch_required "osi-system-settings index.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-system-settings/index.js" \
    "$MODULE_STAGE/osi-system-settings/index.js"

fetch_required "osi-system-settings api.js" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-system-settings/api.js" \
    "$MODULE_STAGE/osi-system-settings/api.js"

# Node-RED loads node files from /srv/node-red/nodes at start. This one puts
# the flows' shared SQLite connection into serialized mode (F-7). It goes into
# the staged payload with everything else (payloads/<stamp>/nodes/), checked
# against the SHA-256 values above; /srv/node-red/nodes/<file> is a link
# through payloads/active, so the one switch moves it with the flows
# (deploy-payload-swap.js, node files). A fetch cut short can leave valid
# JavaScript that does nothing: on any failure the staged copies go, the
# served node files stay as they are, and the deploy stops before anything is
# stopped.
stage_node_files() {
    nf_dir="$PAYLOADS_ROOT/$DEPLOY_STAMP/nodes"
    if ! { rm -rf "$nf_dir" && mkdir -p "$nf_dir"; }; then
        echo "ERROR: could not create $nf_dir" >&2
        return 1
    fi
    if fetch_required "osi-sqlite-serialize node file" \
        "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/nodes/osi-sqlite-serialize.js" \
        "$nf_dir/osi-sqlite-serialize.js" \
        && fetch_required "osi-sqlite-serialize node file (.html)" \
        "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/nodes/osi-sqlite-serialize.html" \
        "$nf_dir/osi-sqlite-serialize.html" \
        && [ "$(file_sha256 "$nf_dir/osi-sqlite-serialize.js")" = "$OSI_SQLITE_SERIALIZE_JS_SHA256" ] \
        && [ "$(file_sha256 "$nf_dir/osi-sqlite-serialize.html")" = "$OSI_SQLITE_SERIALIZE_HTML_SHA256" ]; then
        return 0
    fi
    echo "ERROR: the osi-sqlite-serialize node files did not arrive intact; $NODE_FILES_DIR is unchanged and the deploy stops before anything is stopped" >&2
    rm -rf "$nf_dir"
    return 1
}
stage_node_files || exit 1

# module payload staging begin
# The helper modules above went into payloads/$DEPLOY_STAMP/modules/; the
# runtime package files, edge-channels.json and the codecs stay in place and
# are written after settings.js.
# Seal the module set, keep a copy of each live module it replaces with the
# previous payload (on the first deploy with this layout the live modules are
# real directories), and link modules this gateway does not have yet into the
# staged payload, because npm install needs every file: dependency on disk.
# No module the running flows use changes here: flipTo() switches them with
# flows.json and the GUI while Node-RED is stopped.
echo "--- Helper modules (staged in payloads/$DEPLOY_STAMP/modules; activation deferred) ---"
if ! swap_call sealModules "$DEPLOY_STAMP" >/dev/null; then
    echo "ERROR: the staged helper modules are incomplete; refusing the deploy before anything is stopped" >&2
    exit 1
fi
if [ -n "${PREV_STAMP:-}" ]; then
    if ! module_capture_report="$(swap_call captureModules "$PREV_STAMP" "$DEPLOY_STAMP")"; then
        echo "ERROR: could not keep the live helper modules with payloads/$PREV_STAMP; refusing the deploy before anything is stopped" >&2
        exit 1
    fi
    [ -z "$module_capture_report" ] || printf '%s\n' "$module_capture_report"
    # The rollback payload keeps the node files that run (a payload from
    # before the node files moved into payloads has none).
    if ! swap_call ensureNodeFiles "$PREV_STAMP" >/dev/null; then
        echo "ERROR: could not keep the live node files with payloads/$PREV_STAMP; refusing the deploy before anything is stopped" >&2
        exit 1
    fi
fi
if ! module_link_report="$(swap_call linkNewModules "$DEPLOY_STAMP" "${PREV_STAMP:-}")"; then
    echo "ERROR: could not link the helper modules new in this release; refusing the deploy before anything is stopped" >&2
    exit 1
fi
[ -z "$module_link_report" ] || printf '%s\n' "$module_link_report"
# The switch further down runs after Node-RED is stopped and the migration
# has run; make the same decision now, while a refusal still leaves the
# gateway running.
if ! switch_preflight_report="$(swap_call switchPreflight "$DEPLOY_STAMP" "$GUI_ROOT" "${PREV_STAMP:-}")"; then
    echo "ERROR: the payload switch would refuse the live flows, GUI and helper modules; refusing the deploy before anything is stopped" >&2
    exit 1
fi
[ -z "$switch_preflight_report" ] || printf '%s\n' "$switch_preflight_report"
echo "OK: helper modules staged with payloads/$DEPLOY_STAMP (current: ${PREV_STAMP:-none}; activation deferred)"
# module payload staging end

# rollback target begin
# PREV_STAMP named the payload the gateway serves now; flipTo() keeps that one
# (SERVED_STAMP) while it switches. A failed deploy returns to a payload that
# passed its health check: a deploy killed after its switch leaves a served
# payload that never did, and an older deploy.sh may have written helper files
# into one since.
SERVED_STAMP="${PREV_STAMP:-}"
if [ -n "$SERVED_STAMP" ]; then
    if ! PREV_STAMP="$(swap_call rollbackTarget "$SERVED_STAMP" "$DEPLOY_STAMP")" || [ -z "$PREV_STAMP" ]; then
        echo "ERROR: could not choose the rollback payload; refusing the deploy before anything is stopped" >&2
        exit 1
    fi
    if [ "$PREV_STAMP" != "$SERVED_STAMP" ]; then
        PREV_CAPTURED=0
        echo "WARN: payloads/$SERVED_STAMP never passed a health check or changed since; a failed deploy returns to payloads/$PREV_STAMP" >&2
    elif ! swap_call payloadTrusted "$SERVED_STAMP" >/dev/null; then
        echo "WARN: payloads/$SERVED_STAMP never passed a health check and no healthy payload is retained; it stays the rollback target" >&2
    fi
    # The version in UCI is the served payload's (a payload staged before
    # release-version records existed has none).
    if [ "${FW_PREV_SET:-0}" = 1 ] && [ ! -e "$PAYLOADS_ROOT/$SERVED_STAMP/release-version" ]; then
        printf '%s\n' "$FW_PREV" > "$PAYLOADS_ROOT/$SERVED_STAMP/release-version" || true
    fi
fi
# rollback target end

early_disk_check || exit 1

# page defaults begin
# The stock master uses this title and these exact arguments. Leave other
# layouts alone. Use HUP directly because the init script may restart nginx.
update_page_defaults() (
    file=/etc/nginx/conf.d/luci.locations
    [ -f "$file" ] && [ ! -L "$file" ] && [ "$(readlink -f "$file")" = "$file" ] || return 1
    fixed=4a1c8a01846da7987e17923cd88543856380a395c6cb07aada37c0dd2309e365
    old=6a13396895833ff88c47e14ff00e086a6ab7c4723fe538f0fa7d750eba48ac1c
    digest=$(file_sha256 "$file") || return 1
    case "$digest" in "$old"|"$fixed") ;; *) return 1 ;; esac
    # The previous deploy may have ended between the rename and the reload.
    for saved in "${file%/*}"/.page.??????; do
        [ -d "$saved" ] || continue
        echo "WARN: earlier administration page files remain at $saved. Check them manually." >&2
    done
    pid=$(cat /var/run/nginx.pid) || return 1
    case "$pid" in ''|0*|1|*[!0-9]*) return 1 ;; esac
    set -- -c /etc/nginx/uci.conf -g 'daemon off;'
    master() { [ "$(tr -d '\000' < "/proc/$pid/cmdline")" = "nginx: master process /usr/sbin/nginx $*" ]; }
    master "$@" || return 1
    config=$(/usr/sbin/nginx -T "$@" 2>/dev/null) || return 1
    printf '%s\n' "$config" | grep -Fxq "# configuration file $file:" || return 1
    count=$(printf '%s\n' "$config" | awk '{sub(/#.*/, ""); n+=gsub(/ubus_interpreter/, "")} END {print n+0}')
    page_status() {
        curl -q --proxy '' --noproxy '*' -ks --max-time 5 -o /dev/null -w '%{http_code}' "https://127.0.0.1/$1"
    }
    if [ "$digest" = "$fixed" ]; then
        [ "$count" = 0 ] && status=$(page_status ubus) && [ "$status" = 404 ] || return 1
        return 0
    fi
    [ "$count" = 1 ] || return 1
    # Only a previously working page can block activation on recovery.
    status=$(page_status '') || return 1
    case "$status" in 200|302) ;; *) return 1 ;; esac

    dir=$(mktemp -d "${file%/*}/.page.XXXXXX") || return 1
    trap 'rm -rf "$dir"' EXIT
    cp -p "$file" "$dir/old" && [ "$(file_sha256 "$dir/old")" = "$old" ] || return 1
    # The pinned package file occupies the first 17 lines. Preserve its mode.
    cp -p "$dir/old" "$dir/new" || return 1
    { echo '# LuCI uses admin/ubus. Keep this marker for 60_nginx-luci-support.'
      head -n 17 "$dir/old"
    } > "$dir/new" || return 1
    [ "$(file_sha256 "$dir/new")" = "$fixed" ] && [ ! -L "$file" ] &&
        [ "$(file_sha256 "$file")" = "$old" ] &&
        fsync "$dir/old" "$dir/new" && mv -f "$dir/new" "$file" || return 1
    reload_page() { /usr/sbin/nginx -t "$@" && master "$@" && kill -HUP "$pid"; }
    sent=0
    if reload_page "$@"; then
        # The old workers can still answer while the new ones start.
        sent=1
        attempts=0
        while [ "$attempts" -lt 15 ]; do
            sleep 1
            if status=$(page_status ubus) && [ "$status" = 404 ]; then return 0; fi
            attempts=$((attempts + 1))
        done
    fi
    if ! mv -f "$dir/old" "$file"; then
        trap - EXIT
        echo "WARN: could not restore $file. Saved copy at $dir/old" >&2
    elif [ "$sent" = 1 ] && ! reload_page "$@"; then
        echo "WARN: nginx could not reload the restored administration page settings." >&2
    fi
    status=$(page_status '') || return 2
    case "$status" in 200|302) return 1 ;; *) return 2 ;; esac
)

page_warning=""
if update_page_defaults; then
    echo "OK: administration page defaults checked"
else
    page_result=$?
    page_warning="WARN: the administration page setting is still open or unverified and needs a manual check."
    echo "$page_warning" >&2
    if [ "$page_result" = 2 ]; then
        echo "ERROR: nginx did not answer normally. Stopping before payload activation." >&2
        exit 1
    fi
fi
# page defaults end

# osi-server configuration begin
ensure_osi_server_config || exit 1
# osi-server configuration end

fetch_required "Node-RED settings.js" \
    "feeds/chirpstack-openwrt-feed/apps/node-red/files/settings.js" \
    "/srv/node-red/settings.js" 644 || exit 1

# A previous image may still have a seed script left to run. Update those
# consumers before replacing the recovery writer an existing service can call.
if [ -e /etc/uci-defaults/97_osi_db_seed ]; then
    fetch_required "Outstanding first-boot database seed guard" \
        "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults/97_osi_db_seed" \
        "/etc/uci-defaults/97_osi_db_seed" 755 || exit 1
fi
if [ -e /etc/uci-defaults/98_osi_node_red_seed ]; then
    fetch_required "Outstanding first-boot runtime seed guard" \
        "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults/98_osi_node_red_seed" \
        "/etc/uci-defaults/98_osi_node_red_seed" 755 || exit 1
fi

# Publish dependencies before their consumers; each file uses atomic publication.
install_swap_helper || exit 1
fetch_required "Database recovery hold policy" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-db-integrity/recovery-hold.js" \
    "/usr/share/node-red/osi-db-integrity/recovery-hold.js" 644 || exit 1
fetch_required "Node-RED init script" \
    "feeds/chirpstack-openwrt-feed/apps/node-red/files/node-red.init" \
    "/etc/init.d/node-red" 755 || exit 1
fetch_required "Boot database integrity check" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/osi-db-integrity/index.js" \
    "/usr/share/node-red/osi-db-integrity/index.js" 644 || exit 1

fetch_required "Boot database integrity service" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/init.d/osi-db-integrity" \
    "/etc/init.d/osi-db-integrity" 755 || exit 1

ensure_journal_media_defaults

fetch_required "Gateway identity helper" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/libexec/osi-gateway-identity.sh" \
    "/usr/libexec/osi-gateway-identity.sh" 755 || exit 1

fetch_required "Gateway identity daemon" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/libexec/osi-identityd.sh" \
    "/usr/libexec/osi-identityd.sh" 755 || exit 1

fetch_required "Gateway identity service" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/init.d/osi-identityd" \
    "/etc/init.d/osi-identityd" 755 || exit 1

fetch_required "Gateway identity service enable script" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/uci-defaults/94_osi_identityd_enable" \
    "/etc/uci-defaults/94_osi_identityd_enable" 755 || exit 1

fetch_required "chirpstack-bootstrap.js" \
    "scripts/chirpstack-bootstrap.js" \
    "/srv/node-red/chirpstack-bootstrap.js" 644 || exit 1
if ! publish_bootstrap_receipt "$BOOTSTRAP_SCRIPT_FALLBACK"; then
    echo "ERROR: could not publish the bootstrap deploy receipt" >&2
    exit 1
fi

# issue-183 early secure begin
if ENV_FILE="$CHIRPSTACK_ENV_FILE" node /srv/node-red/chirpstack-bootstrap.js --secure-env-file; then
    :
else
    cs_env_rc=$?
    echo "ERROR: ChirpStack credential env-file safety check failed; refusing deploy" >&2
    exit "$cs_env_rc"
fi
# issue-183 early secure end

fetch_required "ChirpStack bootstrap service" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/etc/init.d/osi-bootstrap" \
    "/etc/init.d/osi-bootstrap" 755 || exit 1
enable_osi_bootstrap

echo "--- Remove legacy gateway GPS sidecar ---"
if [ -x /etc/init.d/osi-gateway-gps ]; then
    /etc/init.d/osi-gateway-gps stop || true
    /etc/init.d/osi-gateway-gps disable || true
fi
rm -f /etc/init.d/osi-gateway-gps /usr/bin/osi-gateway-gps.js
echo "OK"

seed_db_if_missing || exit 1

fetch_required "Node-RED runtime package.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/package.json" \
    "/srv/node-red/package.json" 644 || exit 1

fetch_required "Node-RED runtime package-lock.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/package-lock.json" \
    "/srv/node-red/package-lock.json" 644 || exit 1

stage_command_ledger_dependency

fetch_required "edge-channels.json" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/edge-channels.json" \
    "/srv/node-red/edge-channels.json" 644 || exit 1

fetch_required "STREGA codec" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/strega_gen1_decoder.js" \
    "/srv/node-red/codecs/strega_gen1_decoder.js" 644 || exit 1

fetch_required "STREGA Gen2 codec" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/strega_gen2_decoder.js" \
    "/srv/node-red/codecs/strega_gen2_decoder.js" 644 || exit 1

fetch_required "LSN50 codec" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/dragino_lsn50_decoder.js" \
    "/srv/node-red/codecs/dragino_lsn50_decoder.js" 644 || exit 1

fetch_required "S2120 codec" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/sensecap_s2120_decoder.js" \
    "/srv/node-red/codecs/sensecap_s2120_decoder.js" 644 || exit 1

fetch_required "LoRain codec" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/aquascope_lorain_decoder.js" \
    "/srv/node-red/codecs/aquascope_lorain_decoder.js" 644 || exit 1

fetch_required "UC512 codec" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/milesight_uc512_decoder.js" \
    "/srv/node-red/codecs/milesight_uc512_decoder.js" 644 || exit 1

fetch_required "SDI12 codec" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/dragino_sdi12_decoder.js" \
    "/srv/node-red/codecs/dragino_sdi12_decoder.js" 644 || exit 1

fetch_required "Tektelic KIWI/CLOVER codec" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/tektelic_agriculture_decoder.js" \
    "/srv/node-red/codecs/tektelic_agriculture_decoder.js" 644 || exit 1

fetch_required "Agroscope uplink transform" \
    "conf/full_raspberrypi_bcm27xx_bcm2712/files/usr/share/node-red/codecs/agroscope_uplink_transform.js" \
    "/srv/node-red/codecs/agroscope_uplink_transform.js" 644 || exit 1

# issue-183 Gen2 begin
if [ -f "$CHIRPSTACK_ENV_FILE" ] && \
   ! grep -q 'CHIRPSTACK_PROFILE_STREGA_GEN2=' "$CHIRPSTACK_ENV_FILE" 2>/dev/null; then
    echo "--- Provisioning STREGA Gen2 device profile (one-time) ---"
    cs_env_backup="${CHIRPSTACK_ENV_FILE}.pre-gen2"
    if ENV_FILE="$CHIRPSTACK_ENV_FILE" node /srv/node-red/chirpstack-bootstrap.js --backup-env-file; then
        :
    else
        cs_env_rc=$?
        echo "ERROR: secure ChirpStack recovery backup unavailable; refusing Gen2 provisioning" >&2
        exit "$cs_env_rc"
    fi
    cs_api_key="$(sed -n 's/^CHIRPSTACK_API_KEY=//p' "$CHIRPSTACK_ENV_FILE" | head -1 | tr -d '\r')"
    if ENV_FILE="$CHIRPSTACK_ENV_FILE" CHIRPSTACK_API_KEY="$cs_api_key" OSI_CHIRPSTACK_HELPER="$MODULE_STAGE/osi-chirpstack-helper" node /srv/node-red/chirpstack-bootstrap.js; then
        echo "OK: Gen2 profile provisioned"
    else
        cs_bootstrap_rc=$?
        case "$cs_bootstrap_rc" in
            1)
                echo "WARN: Gen2 profile provisioning failed; valves will register on the Gen1 profile"
                echo "NOTE: pre-provisioning env backup kept at $cs_env_backup"
                ;;
            74)
                echo "ERROR: Gen2 credential env-file operation failed; refusing deploy; recovery backup retained" >&2
                exit 74
                ;;
            *)
                echo "ERROR: Gen2 bootstrap exited unexpectedly ($cs_bootstrap_rc); refusing deploy" >&2
                exit "$cs_bootstrap_rc"
                ;;
        esac
    fi
    if ENV_FILE="$CHIRPSTACK_ENV_FILE" node /srv/node-red/chirpstack-bootstrap.js --secure-env-file; then
        :
    else
        cs_env_rc=$?
        echo "ERROR: ChirpStack credential env-file unsafe after provisioning; refusing deploy" >&2
        exit "$cs_env_rc"
    fi
fi
# issue-183 Gen2 end

# Earlier bootstraps created the Kiwi profile without a codec and wrote
# CHIRPSTACK_PROFILE_CLOVER as an alias of the codec-less RAK field-tester
# profile, so Kiwi and Clover uplinks never decoded. The repair mode reuses the
# gateway's API key and never provisions: it attaches the Tektelic codec to a
# Kiwi or Clover profile that has none (a codec already there is left alone),
# fixes the Clover profile id in one UCI key and one env line, and makes no
# write once all is correct. Each ChirpStack call is bounded at 20 s. Node-RED
# picks the id up at its restart later in this deploy. Never fails the deploy;
# a failure is repeated in the closing banner.
# issue-183 soil begin
soil_profile_repair_failed=0
if grep -q 'CHIRPSTACK_APP_SENSORS=[0-9a-f]\{8\}-' "$CHIRPSTACK_ENV_FILE" 2>/dev/null; then
    echo "--- Kiwi and Clover device profiles (codec and Clover profile id) ---"
    if ENV_FILE="$CHIRPSTACK_ENV_FILE" OSI_CHIRPSTACK_GRPC_DEADLINE_MS=20000 OSI_CHIRPSTACK_HELPER="$MODULE_STAGE/osi-chirpstack-helper" node /srv/node-red/chirpstack-bootstrap.js --repair-soil-profiles; then
        echo "OK: Kiwi and Clover device profiles checked"
    else
        cs_soil_rc=$?
        case "$cs_soil_rc" in
            1)
                soil_profile_repair_failed=1
                echo "WARN: Kiwi/Clover profile repair failed; their uplinks may stay undecoded until it succeeds"
                echo "NOTE: rerun exactly: node /srv/node-red/chirpstack-bootstrap.js --repair-soil-profiles"
                echo "NOTE: never the /usr/share/node-red copy: an older image ignores the flag and re-provisions ChirpStack fully"
                ;;
            74)
                echo "ERROR: soil-profile credential env-file operation failed; refusing deploy; recovery backup retained" >&2
                exit 74
                ;;
            *)
                echo "ERROR: soil-profile repair exited unexpectedly ($cs_soil_rc); refusing deploy" >&2
                exit "$cs_soil_rc"
                ;;
        esac
    fi
fi
# issue-183 soil end
# issue-183 final secure begin
if ENV_FILE="$CHIRPSTACK_ENV_FILE" node /srv/node-red/chirpstack-bootstrap.js --secure-env-file; then
    :
else
    cs_env_rc=$?
    echo "ERROR: ChirpStack credential env-file final safety check failed; refusing deploy" >&2
    exit "$cs_env_rc"
fi
# issue-183 final secure end

materialize_native_sqlite3 || exit 1

echo "--- Node-RED runtime dependencies ---"
npm_log="$TMP_DIR/npm-install.log"
if cd /srv/node-red && npm install --omit=dev --no-fund --no-audit >"$npm_log" 2>&1; then
    tail -20 "$npm_log"
else
    tail -80 "$npm_log" >&2
    echo "ERROR: npm install failed" >&2
    exit 1
fi

verify_native_sqlite3_after_npm || exit 1

install_irrigation_clock_hook || exit 1

# The exit handler discards a stage itself from here on.
DISCARD_STAGE_ON_EXIT=0
install_deploy_exit_trap
quiesce_identityd_for_deploy || exit 1
run_schema_migration || exit 1
activate_command_ledger_dependency || exit 1

fix_mosquitto_ownership() {
    echo "--- Mosquitto ownership ---"
    if [ ! -e /etc/mosquitto/mosquitto.conf ]; then
        echo "SKIP: mosquitto not installed"
        return 0
    fi
    local user="mosquitto"
    if command -v uci >/dev/null 2>&1; then
        local uci_user="$(uci -q get mosquitto.@mosquitto[0].user 2>/dev/null || true)"
        [ -n "$uci_user" ] && user="$uci_user"
    fi
    if ! id -u "$user" >/dev/null 2>&1; then
        echo "SKIP: mosquitto user '$user' does not exist"
        return 0
    fi
    for f in /etc/mosquitto/mosquitto.passwd \
             /etc/mosquitto/mosquitto.acl \
             /var/lib/mosquitto; do
        if [ -e "$f" ]; then
            chown -R "$user:$user" "$f"
            [ -d "$f" ] && chmod 750 "$f" || chmod 0600 "$f" 2>/dev/null || true
        fi
    done
    if [ -e /var/lib/mosquitto/mosquitto.db ]; then
        chown "$user:$user" /var/lib/mosquitto/mosquitto.db
        chmod 0600 /var/lib/mosquitto/mosquitto.db 2>/dev/null || true
    fi
    echo "OK"
}

fix_mosquitto_ownership

echo "--- Flip payload + local health self-check + auto-rollback (5.3 / DD10) ---"

if ! write_payload_compatibility "$DEPLOY_STAMP"; then
    echo "ERROR: could not record the payload's schema compatibility; refusing activation" >&2
    node_red_restart_needed=0
    exit 1
fi

# payload activation begin
DEPLOY_ACTIVATION_ATTEMPTED=1
PAYLOAD_WAS_FLIPPED="$PAYLOAD_FLIPPED"
if [ "$PAYLOAD_FLIPPED" != "1" ]; then
    if ! swap_call markActivated "$DEPLOY_STAMP" >/dev/null || \
       ! swap_call flipTo "$DEPLOY_STAMP" "$GUI_ROOT" "${SERVED_STAMP:-}" >/dev/null; then
        echo "ERROR: paired payload activation failed; leaving Node-RED stopped" >&2
        node_red_restart_needed=0
        exit 1
    fi
    PAYLOAD_FLIPPED=1
    echo "OK: activated flows+GUI payloads/$DEPLOY_STAMP at $(deploy_time)"
    swap_call clearPendingSwitch "$DEPLOY_STAMP" >/dev/null 2>&1 || true
else
    echo "OK: paired payload already active -> payloads/$DEPLOY_STAMP (activated before the post-migration Node-RED restart)"
fi
# A switch ends any earlier hold; the health check below decides.
swap_call writePayloadState "$DEPLOY_STAMP" unverified "switched in by this deploy; its health check is pending" deploy.sh >/dev/null || true

if [ "$PAYLOAD_WAS_FLIPPED" != "1" ]; then
    # Flipped just above: the restart below must read the new version.
    apply_release_firmware_version "${DEPLOY_FIRMWARE_VERSION:-}"
    mark_node_red_log
    repair_health_start restart || true
else
    echo "OK: Node-RED already restarted on the activated pair during migration"
fi

# The boot node can refuse its devices-CHECK rebuild and carry on (it logs
# 'devices rebuild ABORTED'), and /gui answers as soon as the HTTP listener
# binds, before the flows run. So the check waits for the boot node's
# completion line as well as /gui (PR #242). check_node_red_start judges the
# start: healthy, unverified (no failure observed, completion not seen) or
# failed (an observed failure). Only "failed" rolls back, or holds when no
# payload fits the migrated database.
# init log check begin
check_node_red_start "${NODE_RED_INIT_TIMEOUT:-45}" "${NODE_RED_HEALTH_TIMEOUT:-30}"
case "$NODE_RED_START_VERDICT" in
    healthy)
        echo "OK: local health self-check PASSED ($NODE_RED_START_REASON)"
        PROBE_OK=0
        ;;
    unverified)
        echo "WARN: payloads/$DEPLOY_STAMP is running but its start is unverified: $NODE_RED_START_REASON" >&2
        PROBE_OK=unverified
        ;;
    *)
        echo "ALERT: local health self-check FAILED: $NODE_RED_START_REASON" >&2
        PROBE_OK=1
        ;;
esac
# init log check end

if [ "$PROBE_OK" = "0" ]; then
    echo "OK: committing payload $DEPLOY_STAMP"
    rm -f "${SWAP_ROOT:-/srv/node-red}/DEPLOY-HELD"
    if ! swap_call markHealthy "$DEPLOY_STAMP" >/dev/null; then
        health_recorded=0
        echo "WARN: could not record payloads/$DEPLOY_STAMP as healthy; the next deploy will not return to it" >&2
    fi
    swap_call writePayloadState "$DEPLOY_STAMP" healthy "its deploy health check passed" deploy.sh >/dev/null || true
    if recovery_hold_present; then
        node /usr/share/node-red/osi-db-integrity/index.js --record-repair-health "$DB_PATH" "${SWAP_ROOT:-/srv/node-red}/flows.json" || exit 1
    fi
    swap_call clearLegacyCapture >/dev/null || true
    swap_call prunePayloads "$PAYLOAD_KEEP_N" >/dev/null
elif [ "$PROBE_OK" = "unverified" ]; then
    # Unchecked is not failed: the payload stays active and running. Its
    # record stays "activated", so the next deploy (or the retry) owes its
    # check; nothing is pruned or discarded until a check passes.
    rm -f "${SWAP_ROOT:-/srv/node-red}/DEPLOY-HELD"
    swap_call writePayloadState "$DEPLOY_STAMP" unverified "no failure observed, but the start could not be confirmed: $NODE_RED_START_REASON" deploy.sh >/dev/null || true
else
    echo "ALERT: local health self-check FAILED - AUTO-ROLLING-BACK the flows payload and paired GUI" >&2
    # payload rollback begin
    DEPLOY_RECOVERY_INCOMPLETE=1
    DEPLOY_SERVICE_STATE=unknown
    if [ -n "${PREV_STAMP:-}" ]; then
        if ! hold_node_red_stopped; then
            echo "ERROR: could not prove Node-RED stopped before rollback activation; leaving payload links unchanged" >&2
            exit 1
        fi
        DEPLOY_SERVICE_STATE=stopped
        rollback_verify_mode="full"
        if [ "${MIGRATION_RUNNER_AVAILABLE:-0}" != "1" ]; then
            rollback_verify_mode="retained"
        fi
        if ! verify_payload_db_compatibility "$PREV_STAMP" "$rollback_verify_mode"; then
            node_red_restart_needed=0
            echo "ERROR: refusing rollback restart because the retained payload/database pair was not proven compatible" >&2
            exit 1
        fi
        restore_previous_firmware_version
        if ! swap_call flipTo "$PREV_STAMP" "$GUI_ROOT" >/dev/null; then
            echo "ERROR: retained paired payload activation failed; Node-RED remains stopped" >&2
            node_red_restart_needed=0
            exit 1
        fi
        if ! swap_call verifyPair "$PREV_STAMP" "$GUI_ROOT" >/dev/null; then
            node_red_restart_needed=0
            echo "ERROR: restored payload pair could not be verified after activation; Node-RED remains stopped" >&2
            exit 1
        fi
        swap_call markFailed "$DEPLOY_STAMP" "its deploy health check failed" >/dev/null || true
        swap_call writePayloadState "$PREV_STAMP" healthy "returned to after payloads/$DEPLOY_STAMP failed its health check" deploy.sh >/dev/null || true
        DEPLOY_SERVICE_STATE=unknown
        if ! repair_health_start restart; then
            node_red_restart_needed=0
            if hold_node_red_stopped; then DEPLOY_SERVICE_STATE=stopped; fi
            echo "ERROR: Node-RED failed to restart on the restored payload pair; leaving it stopped" >&2
            exit 1
        fi
        rollback_health_timeout="${NODE_RED_HEALTH_TIMEOUT:-30}"
        case "$rollback_health_timeout" in
            ''|*[!0-9]*|0) rollback_health_timeout=30 ;;
        esac
        if ! wait_for_node_red_health "$rollback_health_timeout"; then
            node_red_restart_needed=0
            if hold_node_red_stopped; then DEPLOY_SERVICE_STATE=stopped; fi
            echo "ERROR: Node-RED was not ready after rollback; leaving it stopped" >&2
            exit 1
        fi
        ROLLBACK_RESTORED=1
        DEPLOY_RECOVERY_INCOMPLETE=0
        DEPLOY_SERVICE_STATE=running
        if ! swap_call discardPayload "$DEPLOY_STAMP" >/dev/null; then
            node_red_restart_needed=0
            echo "ERROR: failed activated payload could not be discarded after verified rollback" >&2
            exit 1
        fi
        PAYLOAD_FLIPPED=0
        echo "ROLLED BACK: flows+GUI -> payloads/$PREV_STAMP; Node-RED restarted on last-known-good pair" >&2
        echo "NOTE: any committed DB migration is NOT auto-undone (DD10); restore is an operator call via 1.B1 backup." >&2
        echo "NOTE: run deploy-canary-gate.js from your operator machine for the full cloud verdict." >&2
        exit 1
    fi
    # payload rollback end
    cleanup_failed_first_payload
    echo "ERROR: no previous payload to roll back to; first-deploy payload was removed and Node-RED remains stopped." >&2
    exit 1
fi

# self-check verdict end

echo "--- Gateway identity supervisor ---"
if recovery_hold_present; then
    hold_node_red_stopped || exit 1
    quiesce_identityd_instance || exit 1
    echo "HELD: retirement payload checked; writers and autostart remain stopped until explicit --release-hold"
else
    if ! identityd_service enable; then
        echo "ERROR: failed to enable identityd" >&2
        exit 1
    fi
    identityd_service start
    if ! wait_for_identityd_ready; then
        echo "ERROR: identityd did not become ready after activation" >&2
        exit 1
    fi
fi
DEPLOY_IDENTITYD_STATE=running
[ "$PROBE_OK" != 0 ] || DEPLOY_SERVICE_STATE=running
identityd_deploy_state="disarmed"
echo "OK"

echo "--- Tailscale boot init ---"
tailscale_init_warning=""
install_tailscale_init

boot_warning=""
if ! install_clock_floor; then
    boot_warning="WARN: clock checkpoint installation incomplete. Check the service before relying on offline time."
fi
if ! update_watchcat; then
    boot_warning="$boot_warning WARN: check Watchcat manually. Setup uncertain or update incomplete."
fi
# Without a recorded good start the next deploy can go back to the payload before, whose flows.json
# says localhost: Node-RED would then reach the changed broker only 15 s after each start.
if [ "$PROBE_OK" = 0 ] && [ "${health_recorded:-1}" = 1 ]; then
    update_mosquitto_listener ||
        echo "Message broker left as it is: the check or the change failed. Run the update again. If this line comes back, please report it."
else
    echo "Message broker left as it is: the start of the new version is not confirmed yet. Run the update again."
fi

echo ""
echo "=== Deploy complete. ==="
[ -z "$boot_warning" ] || echo "  $boot_warning" >&2
if [ "$PROBE_OK" = "unverified" ]; then
    echo "  Payload:  /srv/node-red/payloads/$DEPLOY_STAMP (flipped; running, start UNVERIFIED: the next deploy checks it)"
else
    echo "  Payload:  /srv/node-red/payloads/$DEPLOY_STAMP (flipped + local health self-checked)"
fi
echo "  UI:       http://<device-ip>:1880/gui"
echo "  Rollback: automatic for payload failure; committed DB migration restore is the 1.B1 operator path, not auto."
echo ""
if [ "$soil_profile_repair_failed" = 1 ]; then
    echo "  WARN: the Kiwi/Clover profile repair failed (see above); Kiwi and Clover uplinks"
    echo "        may stay undecoded. Rerun exactly (the /srv/node-red copy, never /usr/share):"
    echo "        node $BOOTSTRAP_SCRIPT_FALLBACK --repair-soil-profiles"
    echo ""
fi
if [ -n "$page_warning" ]; then echo "  $page_warning"; fi
if [ -n "$tailscale_init_warning" ]; then
    echo "  $tailscale_init_warning"
    echo ""
fi
print_bootstrap_note
note_chirpstack_wal
# Set only after activation, startup assessment and identityd readiness finish.
DEPLOY_COMPLETED=1
# An unverified start is the deploy's last line (exit 0: the new release runs).
if [ "$PROBE_OK" = "unverified" ]; then
    echo "UNVERIFIED: payloads/$DEPLOY_STAMP runs, but its start could not be confirmed: $NODE_RED_START_REASON. The next deploy checks it again."
fi
