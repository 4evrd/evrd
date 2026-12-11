# UnrealIRCd 6 from unrealircd.org, for dev/e2e-ircds.sh
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends build-essential pkg-config \
	libssl-dev libpcre2-dev libargon2-dev libsodium-dev libc-ares-dev libcurl4-openssl-dev \
	curl ca-certificates openssl && rm -rf /var/lib/apt/lists/*
RUN useradd -m ircd
USER ircd
WORKDIR /home/ircd
RUN curl -fsSL https://www.unrealircd.org/downloads/unrealircd-latest.tar.gz | tar xz \
	&& cd unrealircd-* && yes '' | ./Config && make -j"$(nproc)" && make install \
	&& cd .. && rm -rf unrealircd-*
COPY --chown=ircd unrealircd.conf /home/ircd/unrealircd/conf/unrealircd.conf
EXPOSE 6667
CMD ["/home/ircd/unrealircd/bin/unrealircd", "-F"]
