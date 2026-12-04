# ircd-hybrid (OFTC's and EFnet's family) from source, for dev/e2e-ircds.sh
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends build-essential autoconf automake \
	libtool flex bison libssl-dev libjansson-dev pkg-config git ca-certificates && rm -rf /var/lib/apt/lists/*
RUN git clone --depth 1 --branch 8.2.47 https://github.com/ircd-hybrid/ircd-hybrid /src && cd /src \
	&& ./configure --prefix=/opt/hybrid && make -j"$(nproc)" && make install && rm -rf /src
COPY ircd.conf /opt/hybrid/etc/ircd.conf
# the commands themselves are modules, listed in modules.conf
RUN cp /opt/hybrid/etc/reference.modules.conf /opt/hybrid/etc/modules.conf
RUN useradd ircd && chown -R ircd /opt/hybrid
USER ircd
EXPOSE 6667
CMD ["/opt/hybrid/bin/ircd", "-foreground"]
