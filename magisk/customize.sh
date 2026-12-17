#!/system/bin/sh
SKIPUNZIP=0
case "$ARCH" in
  arm64) B=piratetunnel-linux-arm64 ;;
  arm)   B=piratetunnel-linux-armv7 ;;
  x64)   B=piratetunnel-linux-amd64 ;;
  *) abort "Unsupported architecture: $ARCH" ;;
esac
ui_print "- Installing panel for $ARCH"
mv -f "$MODPATH/bin/$B" "$MODPATH/piratetunnel"
rm -rf "$MODPATH/bin"
set_perm "$MODPATH/piratetunnel" 0 0 0755
set_perm "$MODPATH/service.sh" 0 0 0755
ui_print "- Reboot, then open https://<phone-ip>:21443"
ui_print "- First login: /data/adb/piratetunnel/initial-admin-password.txt"
