# 三节点 MySQL 与 Nacos 冷启动

## 启用范围

默认保留手动启动集群。自动恢复仅适用于由单台 Panel 管理的三成员 InnoDB Cluster。在指定的这一台 Panel 的服务环境中设置 `AIFAR_MYSQL_BOOT_CLUSTER_ID`，值为实例元数据中同一集群的原始 `clusterId`。不填集群名称、IP 或密码。Panel 服务须在网络可用后运行，且能够访问三个 MySQL 端口和原有管理通道。

设置后每次 Panel 进程启动都会尝试一次。计划性整组停服前应撤掉该变量，避免维护期间重启 Panel 触发恢复。取消自动启动只需移除该变量并重新加载对应服务配置。只有指定的集群会被选中，替换节点后按当前登记成员解析。

## 恢复与核验

1. Panel 在四分钟内等待三个端口可达。存在未完成的升级检查点、维护状态、成员不足或操作锁冲突时不执行恢复。未派发的原因查 Panel 启动日志。
2. 任务中心查找创建方 `system:mysql-boot` 的 `database.mysql.cluster.start` 任务。脚本读取每个成员的视图。已全部在线且主库一致时不重复恢复。部分在线、身份重复、事务分叉或预演失败时停止，保留现场。不会强制指定主库或重新克隆。
3. 全组离线时使用覆盖所有成员事务的节点执行预演，再调用 MySQL Shell 恢复。核对三台成员视图一致、有唯一主库且全部在线。手动入口使用同一任务流程。
4. 新装、替换的外部 MySQL 模式 Nacos 使用随包的 JDK 和 JDBC 驱动，读取现有 application.properties。数据库可写且可读 config_info 后才启动 JVM。独立内置存储模式不启用该检查。用 `journalctl -b -u aifar-nacos` 核对等待和就绪顺序，再检查 Nacos readiness 和实际配置数据。

## 已有 Nacos

单独替换 Panel 二进制不会改写既有 systemd 单元。在有维护窗口时才为已有节点单独部署探针。标准安装目录示例使用本仓库的 `backend/internal/apps/nacos/templates/prepare-db-wait.sh`，以服务用户运行 `runuser -u aifar-nacos -- sh prepare-db-wait.sh /aifar/apps/nacos`。需具备配套 JDK 的 jar 和 javac 以及 Nacos 发行包内唯一的 MySQL Connector/J。脚本可通过标准输入传给服务用户执行。

为 aifar-nacos.service 增加单独的 systemd 配置片段，按实际路径和原有启动模式替换下列示例。外接数据库的单机模式保留 `-m standalone`。启动包装脚本校验 Java 可执行文件并把进程号交给 systemd，避免后台写日志时识别错主进程。

```ini
[Unit]
After=aifar-mysql.service aifar-mysql-router.service

[Service]
TimeoutStartSec=240
ExecStartPre=/aifar/apps/nacos/jdk/bin/java -Xmx48m -cp /aifar/apps/nacos/nacos/bin/aifar-db-wait:/aifar/apps/nacos/nacos/bin/aifar-db-wait/mysql.jar WaitDatabase /aifar/apps/nacos/nacos/conf/application.properties
RuntimeDirectory=aifar-nacos
RuntimeDirectoryMode=0750
PIDFile=/run/aifar-nacos/main.pid
ExecStart=
ExecStart=/bin/bash /aifar/apps/nacos/nacos/bin/aifar-start.sh -m cluster
Restart=always
```

执行 `systemctl daemon-reload` 后在下一次计划启动时生效。回退时只移除新增的配置片段并重新加载。不要把密码放进单元或命令行。

## 验收

验证时同时保留迁移前、关机前和启动后的快照。跨重启按主机标识、MySQL UUID、服务集合和实际状态核对节点。PID 及单调时钟启动时间只在同一次开机期间比较。检查 Router 读写路由、Redis 数据及 Sentinel 仲裁、Nacos 成员及配置、退役机服务状态、Panel 实例归属，并独立核对业务库。实验室专用 oe03 控制台修复脚本不进入产品安装或升级流程。
