#!/bin/sh
getent group mergen >/dev/null || groupadd -r mergen
getent passwd mergen >/dev/null ||
    useradd -r -g mergen -d /etc/mergen -s /sbin/nologin -c "mergen" mergen
exit 0
