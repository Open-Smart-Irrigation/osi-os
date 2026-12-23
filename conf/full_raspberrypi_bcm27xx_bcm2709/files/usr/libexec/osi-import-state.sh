#!/bin/sh
# The state of a card that carries a farm imported from a 0.9 card.
# Sourced by the init scripts and by /etc/uci-defaults. Reads files only.
#
# The two holds and the name of the manifest are the state; there is no other
# record of it. On a card that was never imported the state is "none" and
# every caller keeps its ordinary path. Whatever does not match one line of
# the table in osi_import_state is "invalid", and nothing starts.

# osi_import_entry PATH: absent, file or other. A link is other, also a dangling
# one, and so is a name that its folder lists but that cannot be read: a hold
# on a damaged filesystem must not count as removed.
osi_import_entry() {
    local folder="${1%/*}" name="${1##*/}" listed
    if [ -L "$1" ]; then echo other; return 0; fi
    if [ -f "$1" ]; then echo file; return 0; fi
    if [ -e "$1" ]; then echo other; return 0; fi
    for listed in "$folder/${name%?}"["${name#"${name%?}"}"]; do
        if [ "$listed" = "$1" ]; then echo other; return 0; fi
    done
    echo absent
}

# osi_import_complete [ROOT]: stage A finished. The stamp is there, and the env
# file has the API key and the 13 saved IDs, each exactly once.
osi_import_complete() {
    local env_file="${1:-}/srv/node-red/.chirpstack.env"
    [ "$(osi_import_entry "${1:-}/etc/osi-bootstrap.done")" = file ] || return 1
    [ "$(osi_import_entry "$env_file")" = file ] || return 1
    LC_ALL=C awk '
        function trim(text) { gsub(/^[ \t\r]+|[ \t\r]+$/, "", text); return text }
        BEGIN {
            count = split("APP_SENSORS APP_ACTUATORS APP_FIELD_TESTER PROFILE_KIWI PROFILE_STREGA PROFILE_STREGA_GEN2 PROFILE_LSN50 PROFILE_CLOVER PROFILE_RAK10701 PROFILE_S2120 PROFILE_LORAIN PROFILE_UC512 PROFILE_SDI12", ids, " ")
            for (i = 1; i <= count; i++) wanted["CHIRPSTACK_" ids[i]] = 1
        }
        {
            line = trim($0)
            at = index(line, "=")
            if (line ~ /^#/ || !at) next
            key = trim(substr(line, 1, at - 1))
            value = trim(substr(line, at + 1))
            sub(/^["\047]/, "", value)
            sub(/["\047]$/, "", value)
            if (key == "CHIRPSTACK_API_KEY") { keys++; if (value != "") key_ok = 1 }
            if (!(key in wanted)) next
            if (seen[key]++ || length(value) != 36 || value ~ /[^0-9a-f-]/) bad = 1
            else good++
        }
        END { exit !(keys == 1 && key_ok && !bad && good == count) }
    ' "$env_file" 2>/dev/null
}

# osi_import_state [ROOT] prints one word:
#   none ready checked started held confirmed invalid
osi_import_state() {
    local root="${1:-}"
    local dir="$root/data/osi-import" cmdline marked=no hold recovery ready checked started
    cmdline="$(cat "$root/proc/cmdline" 2>/dev/null)" || { echo invalid; return 0; }
    case " $cmdline " in *" osi.import=1 "*) marked=yes ;; esac
    hold="$(osi_import_entry "$root/etc/osi-import.hold")"
    if [ "$(osi_import_entry "$dir")" = absent ]; then
        case "$marked $hold" in
            'no absent') echo none ;;
            *) echo invalid ;;
        esac
        return 0
    fi
    if [ -L "$dir" ] || [ ! -d "$dir" ]; then echo invalid; return 0; fi
    recovery="$(osi_import_entry "$root/data/db/farming.db.osi-recovery")"
    ready="$(osi_import_entry "$dir/manifest")"
    checked="$(osi_import_entry "$dir/manifest.checked")"
    started="$(osi_import_entry "$dir/manifest.started")"
    case "$hold $recovery $ready $checked $started" in
        'file file file absent absent') echo ready ;;
        'file file absent file absent') echo checked ;;
        'file file absent absent file') echo started ;;
        'file absent absent absent file')
            if osi_import_complete "$root"; then echo held; else echo invalid; fi ;;
        'absent absent absent absent file') echo confirmed ;;
        *) echo invalid ;;
    esac
}

# osi_import_allows CLASS: may this service start now? CLASS is transmit,
# concentratord, chirpstack, profiles, identityd or edge. Only stage A in
# osi-bootstrap sets OSI_IMPORT_STAGE_A, for one call at a time, so a start by
# hand, a reload or a reboot never has it.
osi_import_allows() {
    local state
    state="$(osi_import_state)"
    case "$state" in
        none|confirmed) return 0 ;;
        invalid)
            logger -t osi-import 'OSI_IMPORT REFUSED hold_state_invalid'
            return 1 ;;
    esac
    case "$state $1 ${OSI_IMPORT_STAGE_A:-}" in
        'held chirpstack '*|'held edge '*) return 0 ;;
        'started chirpstack 1'|'started concentratord 1') return 0 ;;
    esac
    logger -t osi-import "$1 not started: imported card, state $state"
    return 1
}
