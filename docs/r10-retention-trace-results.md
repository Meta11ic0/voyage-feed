# R-10.4-a 实现与验证状态

2026-12-13进行中，实施后四席复核未补齐，不能关闭本步或E2。协议见[逐批诊断量具](r10-retention-trace-protocol.md)。

实现包含默认nil的保留清理内部诊断、同进程单调S/B/C/D时间、客户端持锁上下界、固定256队列与独占0600 JSONL文件、逐轮逐批身份及计数、与HTTP共享2秒预算的Seal，以及独立Python完整性校验器。原DeleteExpiredBatch/Maintain入口、SQL文本顺序、5000行上限、逐批截止点重读、末尾空批与默认保留期不变。只有VF_R10_RETENTION_TRACE_PATH非空才开启。

成功批的持锁上下界可独立用相对S的偏移重算；失败/commit不明无成功区间。回滚失败仅确认“已尝试回滚”，错误投递时服务端释放仍未知，不能把它纳入性能验收。Seal(false)、丢批、写/flush/sync/close失败或缺完整外部Seal与进程退出回执均不能据footer单独判有效。

本机全模块`go test -race -count=1 ./...`通过；独立测试镜像`sha256:29f68fd12402dcd3f42c93763c12602553376f33acf09415f6583b4f52670e4d`内go vet与全模块race通过。Python当前33项通过（包括既有容量/监管与新增日志校验）。早期失败保留：默认GOCACHE只读；换/tmp缓存后沙箱禁止localhost监听。获得本机监听授权后才通过，不把环境失败写成测试成功。

实施复核已修复开发与测试共同指出的连接失败零批漏判、零轮次假通过和跨轮末批关联；新增失败轮次、单飞轮次及本轮末批检查。随后评审Agent触及用量上限，实施后完整复核待恢复；回滚失败语义补充待原席位确认。首轮完整集成因专用库trust认证导致既有错误密码拒绝用例失败，已保留原卷/日志，改用新密码认证卷重跑；store已通过，整套不能据此记通过。真实容器人工操作与开销A/B按实际结果追加，不预填通过。

证据目录`.specstory/r10-trace-20261213/`不随Git同步：full-unit-localhost.log、docker-build-test.log、all-python.log、integration.log，以及失败原始日志。专用测试项目voyage-feed-r10-trace-test使用自己的voyage_test库/命名卷，没有宿主DB端口。长段项目的镜像、数据、监管文件未改变。并行主机编译/测试在长段速率报告披露，首600秒窗口早于这些操作。

认证修正后的完整集成已退出0：store52.127秒、cmd259.055秒，dataset/engine/httpapi/stream均通过；两项新增实库用例参与。Python最终33项通过。真实容器手工发起验证进行中，待结果追加；开销A/B与四席实施复核仍未完成。

真实容器手动发起验证已通过：3轮3空批的完整诊断文件与外部Seal/exit0回执通过独立校验，停机0.824828秒；默认关闭路径无人订阅持续推进、snapshot/events/bars HTTP200、完整分钟逐笔回算、Smoke WS接续/重连及同卷restart/旧数据复读均通过。专用项目已down，两份测试卷保留。该空批正例不是E2删除实测；开销A/B与实施后复核待补。
