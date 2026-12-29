# Broadcaster

公开发布服务。使用 [配置模板](configs.tmpl/config.yaml) 与 [注册模板](configs.tmpl/registry.yaml)，启用前核对[直连地址、注册条件和排空步骤](../../tools/roomdemo/README.md#调用已部署的-broadcaster)。从 Roma 仓根执行 `go run ./app/broadcaster/cmd/broadcastdemo` 可以用回环端口演示双入口、排空、单推和多播，不接入部署服务。
