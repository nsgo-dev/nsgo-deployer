# A server for the integration test: sshd and Docker in one container.
FROM docker:29-dind
RUN apk add --no-cache openssh-server && ssh-keygen -A && mkdir -p /root/.ssh && chmod 700 /root/.ssh && sed -i 's/^AllowTcpForwarding no/AllowTcpForwarding yes/' /etc/ssh/sshd_config && printf 'MaxStartups 500\n' >>/etc/ssh/sshd_config && sed -i 's/^root:!/root:*/' /etc/shadow
# Port 2222 is a stricter server with a password login, and port 2223 one that forwards nothing at all.
CMD ["sh", "-c", "echo \"$AUTHORIZED_KEY\" >/root/.ssh/authorized_keys && chmod 600 /root/.ssh/authorized_keys && echo \"root:$ROOT_PASSWORD\" | chpasswd && /usr/sbin/sshd && /usr/sbin/sshd -p 2222 -o AllowTcpForwarding=local -o PermitRootLogin=yes -o PasswordAuthentication=yes && /usr/sbin/sshd -p 2223 -o AllowTcpForwarding=no && exec dockerd-entrypoint.sh dockerd $DOCKERD_ARGS"]
