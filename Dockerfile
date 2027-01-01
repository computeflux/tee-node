FROM wetee/ego-ubuntu-24-04:1.11.1
WORKDIR /

RUN mkdir -p /token_chain_data

ADD hack/build/dsecret  /

# 入口脚本：启动前按 PCCS_URL 环境变量重写 /etc/sgx_default_qcnl.conf
# （ego 基础镜像烘焙的 QCNL 配置指向 k8s 集群内部地址，普通环境无法解析；
#   QCNL 无环境变量覆盖机制，只能改文件。未设 PCCS_URL 时行为与旧版一致）。
ADD hack/docker-entrypoint.sh /usr/local/bin/node-entrypoint.sh
RUN chmod +x /usr/local/bin/node-entrypoint.sh

# 非 TEE 节点的 ClientSgxVerify 通过独立的 sgx-verify-service 容器验证 report，
# 服务地址用 SGX_VERIFY_SERVICE_URL 指定（见 hack/node-v2-deploy-docker.sh）。
# 默认使用硬件 SGX；需要模拟时用 `docker run -e OE_SIMULATION=1` 覆盖。
CMD ["/usr/local/bin/node-entrypoint.sh"]
