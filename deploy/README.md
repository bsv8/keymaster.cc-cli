# Linux systemd 部署

按照[构建说明](../README.md#构建)将 Web 和托盘嵌入同一个 km。安装程序使用内置的 [unit 模板](../cmd/km/km.service.tmpl)。

```sh
sudo ./km install --data-dir /var/lib/km
```

新目录先执行 `sudo -u km /usr/local/bin/km daemon --no-tray --data-dir /var/lib/km`，在浏览器新建或导入钱包后停止该进程。已有钱包可直接复用，安装前准备好 [Keyora 配置](../README.md#使用新模型)，安装器会尝试启动已有钱包的服务。

在 Keyora 为 km 创建应用并授予本机 Agent 访问权限。应用中保存 `WALLET_PASSWORD`，内容为本机 KeyHold 的解密密码。令牌文件默认 `/etc/km/keyora-token`，属主 km、权限 0600。服务用户需要能访问 `/run/keyora/agent.sock`。如需调整，在 systemd 覆盖配置中设置 `KM_KEYORA_SOCKET` 和 `KM_KEYORA_TOKEN_FILE` 的绝对路径。

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now km
journalctl -u km
```

等待 Keyora 审批后，km 领取密码并在本机解密。若领取或解密失败，修正配置后执行 `sudo systemctl restart km`。
