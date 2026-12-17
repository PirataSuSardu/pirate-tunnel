#!/system/bin/sh
# Starts the panel after boot and restarts it whenever it exits
# (crash or self-update). Data lives in /data/adb/piratetunnel.
MODDIR=${0%/*}
DATA=/data/adb/piratetunnel
mkdir -p $DATA
(
  until [ "$(getprop sys.boot_completed)" = "1" ]; do sleep 5; done
  sleep 10
  while [ ! -f "$MODDIR/disable" ] && [ ! -f "$MODDIR/remove" ]; do
    "$MODDIR/piratetunnel" -dir "$DATA" >> "$DATA/crash.log" 2>&1
    tail -c 200000 "$DATA/crash.log" > "$DATA/crash.log.tmp" 2>/dev/null && mv "$DATA/crash.log.tmp" "$DATA/crash.log"
    sleep 5
  done
) &
