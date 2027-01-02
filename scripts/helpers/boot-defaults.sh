# Stand-ins for the extracted deploy steps on a private filesystem.
fsync() { test -f "$1"; }
curl() {
    if [ "$DEPLOY_OFFLINE_MODE" = 1 ]; then
        [ "$1" = -q ] || return 1
        shift 5
    fi
    [ "$1" = -fsSLo ] || return 1
    if [ "$MODE" = interrupted ]; then echo partial >"$2"; return 1; fi
    cp "$3" "$2"
}
service_stub() {
    echo "$1" >>calls
    if [ "$1" = enable ]; then
        for link in S15 K89; do
            ln -sf ../init.d/osi-clock-floor "etc/rc.d/${link}osi-clock-floor"
        done
    fi
}
# Only substitute the two package hashes. Read real config and download bytes.
file_sha256() {
    case "$1" in
        */init.d/watchcat) echo bcf6e1230539f2ee44ad627b2331b1387a0af88068a57a4d739dd6b61299bcfe ;;
        */usr/bin/watchcat.sh) echo 3b9189ef134b1f7a8bf77643e54d2c1f44674affc375d7451361c9cb7fc37265 ;;
        *) actual_sha "$1" ;;
    esac
}
uci() {
    if [ "$2" = 'mosquitto.@owrt[0].use_uci' ]; then
        [ "$1" = get ] || return 1
        [ "$MODE" != unset ] || return 1
        if [ "$MODE" = use-uci ]; then echo 1; else echo 0; fi
        return
    fi
    if [ "$1" = get ]; then
        [ "$MODE" = site ] || return 1
        case "$2" in *.mode) echo ping_reboot;; *.pinghosts) echo 192.0.2.1;; *) return 1;; esac
        return
    fi
    [ "$MODE" != uci-error ] || return 1
    if [ "$1" = changes ]; then
        if [ "$MODE" = pending ]; then echo pending; fi
        return 0
    fi
    cat <<'SHOW'
watchcat.@watchcat[0]=watchcat
watchcat.@watchcat[0].period='6h'
watchcat.@watchcat[0].mode='ping_reboot'
watchcat.@watchcat[0].pinghosts='8.8.8.8'
watchcat.@watchcat[0].forcedelay='30'
SHOW
    if [ "$MODE" = modified ]; then echo changed; fi
}
ubus() {
    if [ -e stopped ]; then echo '{}'; return; fi
    if [ "$MODE" = unknown ]; then return 1; fi
    extra=''
    if [ "$MODE" = extra ]; then extra=',"other":{}'; fi
    echo '{"watchcat":{"instances":{"factory":{"running":true,"command":["/usr/bin/watchcat.sh","ping_reboot","21600","30","8.8.8.8","60","standard","any"]}'"$extra"'}}}'
}
awk() {
    if [ "$MODE" = no-awk ]; then return 127; fi
    command awk "$@"
}
# Simulate a failed write and an incomplete result.
sed() {
    case "$MODE" in
        write-error) command sed "$@"; return 1 ;;
        corrupt) echo partial ;;
        *) command sed "$@" ;;
    esac
}
