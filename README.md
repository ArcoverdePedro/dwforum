# dwforum

Fórum minimalista para rodar como **serviço onion (Tor)**, feito para quase não precisar de manutenção.

- **Zero JavaScript**: funciona no Tor Browser no nível de segurança "Safest". A CSP bloqueia qualquer script.
- **Nenhuma requisição externa**: sem CDN, fontes ou analytics. Nenhum IP é registrado (atrás do Tor eles nem existem).
- **O container do fórum não tem rede** (`network_mode: none`). O Tor fala com ele por um socket Unix, então mesmo um bug no app não consegue vazar o IP do servidor.
- Binário Go único + SQLite, numa imagem distroless (sem shell), somente leitura, sem capabilities.
- Contas sem e-mail, sessões com tokens com hash, CSRF em todos os formulários, bcrypt, intervalo mínimo entre posts e limite de cadastros.
- Moderação: criar/apagar seções, apagar posts/tópicos, trancar tópicos, banir (com opção de apagar todo o conteúdo do usuário).

## Como a atualização automática funciona

```
Renovate (pipeline agendado diário)
   └─ abre MR de dependência (Go, imagens Docker, imagens do CI, o próprio Renovate)
        └─ CI: testes + govulncheck + build + Trivy
             └─ passou? merge automático (exceto updates "major")
                  └─ CI na main promove as imagens para :latest
                       └─ servidor: timer systemd diário → backup + pull + restart

Rebuild semanal (pipeline agendado) → imagens base novas + patches do Alpine/Tor
```

Você só precisa olhar o GitLab se um MR "major" ficar aberto ou se um pipeline falhar (o GitLab avisa por e-mail).

## Configuração no GitLab (uma vez só)

1. **Settings → Merge requests**: marque *Pipelines must succeed*. É isso que impede o Renovate de fazer merge de algo quebrado.
2. **Settings → Access tokens**: crie um *Project access token* com role **Maintainer** e escopos `api` e `write_repository`.
3. **Settings → CI/CD → Variables**: adicione `RENOVATE_TOKEN` com esse token (Masked + Protected).
   Opcional: `GITHUB_COM_TOKEN` (token do GitHub sem permissões) para o Renovate trazer changelogs.
4. **Build → Pipeline schedules**, na branch `main`:
   - `renovate`: diário (ex.: `0 3 * * *`), variável `RENOVATE=true`.
   - `rebuild`: semanal (ex.: `0 2 * * 1`), sem variáveis.
5. **Settings → Packages and registries → Cleanup policies**: ative a limpeza das tags antigas (mantenha `latest`), pois cada commit gera uma tag.

O CI usa `docker:dind` no build, que funciona nos runners compartilhados do GitLab.com. Em runner próprio, ele precisa de `privileged = true`.

## Instalação no servidor

Requisitos: Linux com Docker e o plugin Compose. Em Debian/Ubuntu, ative também as atualizações automáticas do sistema (`apt install unattended-upgrades`).

```sh
sudo git clone <url-deste-repo> /opt/dwforum
cd /opt/dwforum
sudo cp .env.example .env && sudo nano .env      # ajuste REGISTRY_IMAGE e o título

# Só se o projeto for privado: crie um Deploy token (read_registry) e faça login
sudo docker login registry.gitlab.com

sudo docker compose pull && sudo docker compose up -d
sudo docker compose exec tor cat /var/lib/tor/forum/hostname   # seu endereço .onion

# Atualização automática diária
sudo cp deploy/forum-update.service deploy/forum-update.timer /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now forum-update.timer
```

Depois, cadastre sua conta pelo site e torne-a admin:

```sh
sudo docker compose exec forum /forum -make-admin SEU_NOME
```

Pelo link **admin** no topo da página, crie as seções do fórum.

## Backups: a única coisa que você precisa guardar

| Volume | Conteúdo | Se perder |
|---|---|---|
| `dwforum_tor-data` | **chave privada do .onion** | o endereço do fórum muda para sempre |
| `dwforum_forum-data` | banco de dados (`forum.db`) e `backup-1.db` … `backup-7.db` (uma cópia por dia da semana, feita pelo timer) | perde usuários e posts |

Copie os dois para fora do servidor de vez em quando (criptografados). As cópias diárias guardam os últimos 7 dias: protegem contra corrupção do banco e contra um erro de moderação percebido com atraso, mas não contra a perda do disco.

```sh
sudo docker run --rm -v dwforum_tor-data:/t -v dwforum_forum-data:/f -v "$PWD":/out alpine \
  sh -c 'tar czf /out/dwforum-backup.tgz /t /f/backup-*.db'
```

## Configuração (`.env`)

| Variável | Padrão | |
|---|---|---|
| `FORUM_TITLE` | `Fórum` | nome exibido |
| `FORUM_REGISTRATION_OPEN` | `true` | `false` fecha novos cadastros |
| `FORUM_POST_COOLDOWN` | `20` | segundos entre posts por usuário (admins não têm limite) |

## Desenvolvimento

```sh
go test ./...
FORUM_DB=./dev.db FORUM_ADDR=:8080 go run .   # http://localhost:8080
git config core.hooksPath .githooks         # pre-commit: gofmt, URLs externas, golangci-lint, gitleaks
```

Sem Go instalado:

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.27-alpine go test ./...
```

## Cuidados operacionais

- Não rode outros serviços públicos (site normal, SSH com banner identificável etc.) no mesmo servidor sem pensar em correlação.
- O fórum mostra horários em UTC e não registra IPs nem user agents. Os logs do Docker guardam só erros do app e mensagens do Tor (rotacionados, máx. 10 MB).
- Se uma atualização deixar o fórum fora do ar, o timer falha: veja com `systemctl --failed` e `journalctl -u forum-update`.
- Se aparecer spam, feche os cadastros (`FORUM_REGISTRATION_OPEN=false`) ou aumente `FORUM_POST_COOLDOWN`, e use "banir + apagar posts".
