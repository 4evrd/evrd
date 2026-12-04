# Solanum (Libera.Chat's ircd; the charybdis/ratbox family) from source,
# for dev/e2e-ircds.sh
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends build-essential meson ninja-build \
	flex bison libltdl-dev libssl-dev libsqlite3-dev pkg-config git ca-certificates && rm -rf /var/lib/apt/lists/*
RUN git clone --depth 1 https://github.com/solanum-ircd/solanum /src && cd /src \
	&& meson setup build --prefix=/opt/solanum && meson compile -C build && meson install -C build && rm -rf /src
COPY ircd.conf /opt/solanum/etc/ircd.conf
RUN useradd ircd && chown -R ircd /opt/solanum
USER ircd
EXPOSE 6667
CMD ["/opt/solanum/bin/solanum", "-foreground"]
