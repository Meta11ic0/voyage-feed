# R-10.4-a 默认关闭的逐批清理量具

状态：四席第二轮已确认，实施与离线验证中；实施后复核待补齐。仅实现诊断与离线/隔离测试，不关闭E2或R-10。运行中的R-10.3镜像及冻结源不改；诊断镜像必须另名，当前长段结束前不接入长库。

## 时间与事务口径

保留DeleteExpiredBatch/Maintain原入口；内部辅助接受可空诊断轮次。nil默认路径不创建队列/协程/时间戳或诊断文件，不改变SQL文本、顺序、每批截止值重读、5000行上限与空批提交。

启用后每批同一Go进程以带单调分量的time.Time记录：S为FOR UPDATE调用前；B为成功Scan返回后；C为调用Commit前；D为Commit成功返回后。仅Commit明确成功且S≤B≤C≤D输出`hold_lower_ns=C-B`和`hold_upper_ns=D-S`。这是客户端观测的持锁上下界区间，上界含等待/网络；不是精确服务端持锁耗时。UTC时间只做关联，不参与差值。

begin/lock/delete/min/update/commit错误按phase记录，回滚尝试后才投递。commit错误视为不确定，rollback失败视为释放未确认；均无成功区间。成功提交后的ErrTxClosed回滚不算失败。诊断不改变原错误返回及数据库错误指标，成功批及回滚已确认批不在市场行锁内格式化/编码/入队/写文件。回滚失败时释放未确认，错误遥测在回滚尝试后投递，不能保证此时服务端已释放锁；该类批无持锁区间且整段不得用于性能验收，仍按原Runner路径关闭失败连接。不能把失败批的投递时刻称为无持锁。

## 队列、身份与落盘

显式实验环境变量`VF_R10_RETENTION_TRACE_PATH`为空时关闭；非空只接受绝对路径，以O_EXCL新建0600文件，拒绝覆盖已有证据。随机run_id唯一，轮次在实际启动维护时递增（包括连接失败），每轮batch从1连续，记录触发tick、锁内tick、cutoff、committed deleted/empty、result/phase、rollback确认及时间。错误只记阶段/类别，不写原错误或连接串。

固定256条有界队列，事务后select/default投递，不等写者。单个后台写者输出JSONL header、round_start、batch、round_end、footer。记录started/completed/produced/enqueued/emitted/dropped计数。丢弃、写/flush/sync错误、未完成生产者或缺footer均使测量无效；外部解析须核唯一ID与完整计数、连续轮次/批次/事件序号，不能只看success字段。文件sync完成才可当保存完成，正常footer内容声明的是写者完整性，外部仍核落盘与源/镜像。

不关闭生产channel以避免晚到者panic；Seal与投递在事务外短锁协调。Seal仅在生成器实际done后调用；10秒预算耗尽则Seal(false)标无效。默认应用原13秒停机总预算不扩展：trace drain与HTTP Shutdown共用现有2秒上下文并行，超时留下缺footer/invalid，不继续等待阻塞文件写入；最后池关闭仍1秒。异常os.Exit的缺footer不能冒充完成。

## 验证与边界

先做可注入事务替身已知答案：默认路径不调用诊断时钟、成功/空批相同SQL顺序与返回、锁竞争时间属于上界、begin/lock/delete/min/update/commit错误、rollback失败无区间、无锁内投递。队列满/写失败/flush或sync失败、Seal竞争、未停止生产者与写者挂起有界返回、ID/计数完整性，用race验证。配置错误拒绝覆盖/相对路径；隔离PostgreSQL验证默认/启用在相同初始库与固定水位时删行/水位一致，回归现有集成及真实容器停机预算。

诊断开销以同一诊断构建开/关做A/B另量，不把新构建与首段旧镜像当同构性能。真正E2前还需读/WS/逐步延迟、统计与WAL/检查点采集器的独立实施/实机自检；有诊断文件不等于清理实测通过。
