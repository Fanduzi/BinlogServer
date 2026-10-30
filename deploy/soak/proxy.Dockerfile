# soak proxy image: tc/iptables must be present at start, not after a runtime
# apt-get that races the cp/worker boot; curl serves the healthcheck.
FROM python:3.12-slim
RUN apt-get update -qq \
 && apt-get install -y -qq iproute2 iptables curl >/dev/null \
 && rm -rf /var/lib/apt/lists/*
COPY proxy.py /proxy.py
ENTRYPOINT ["python3", "/proxy.py"]
