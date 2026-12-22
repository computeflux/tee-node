FROM wetee/ego-ubuntu-24-04:1.11.1
WORKDIR /

RUN mkdir -p /token_chain_data

ADD hack/build/dsecret  /

# 非 TEE 节点的 ClientSgxVerify 通过独立的 sgx-verify-service 容器验证 report，
# 服务地址用 SGX_VERIFY_SERVICE_URL 指定（见 hack/node-v2-deploy-docker.sh）。
# 默认使用硬件 SGX；需要模拟时用 `docker run -e OE_SIMULATION=1` 覆盖。
CMD ["/bin/sh", "-c", "exec ego run dsecret"]
