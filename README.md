# dwforum

Fórum minimalista para rodar como **serviço onion (Tor)**, feito para quase não precisar de manutenção.

- **Zero JavaScript**: funciona no Tor Browser no nível de segurança "Safest". A CSP bloqueia qualquer script.
- **Nenhuma requisição externa**: sem CDN, fontes ou analytics. Nenhum IP é registrado (atrás do Tor eles nem existem).
- **O container do fórum não tem rede** (`network_mode: none`). O Tor fala com ele por um socket Unix, então mesmo um bug no app não consegue vazar o IP do servidor.
- Binário Rust único e estático + SQLite, numa imagem distroless (sem shell), somente leitura, sem capabilities.
- Contas sem e-mail, sessões com tokens com hash, CSRF em todos os formulários, bcrypt, intervalo mínimo entre posts e limite de cadastros. Os limites de login e cadastro valem por circuito Tor (o Tor informa o ID do circuito ao fórum), então um visitante não consegue bloquear o acesso dos outros. Cada conta aceita ainda 10 senhas erradas seguidas, depois uma por minuto; uma senha certa zera a contagem.
- Moderação: criar/apagar seções, apagar posts/tópicos, trancar tópicos, banir (com opção de apagar todo o conteúdo do usuário).

## Subir (no servidor)

Requisitos: Linux com Docker e o plugin Compose. Em Debian/Ubuntu, ative também as atualizações automáticas do sistema (`apt install unattended-upgrades`).

```sh
sudo git clone <url-deste-repo> /opt/dwforum && cd /opt/dwforum
sudo cp .env.example .env && sudo nano .env               # defina SUPERUSER e SUPERPASS (admin)
sudo docker compose up -d --build                           # constrói e sobe (alguns minutos na 1ª vez)
sudo docker compose logs tor | grep onion                      # seu endereço .onion

# Atualização automática diária (backup + imagens novas + restart)
sudo cp deploy/forum-update.service deploy/forum-update.timer /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now forum-update.timer
```

O endereço `.onion` é criado sozinho na primeira subida e aparece em destaque no log do Tor (`Forum online em: http://….onion`). Com `docker compose up --build` (sem `-d`) ele aparece direto no terminal. A chave fica no volume `tor-data`, então o endereço é o mesmo nas próximas subidas.

Pronto: o fórum já vem com a seção **Geral** e com o admin definido em `SUPERUSER`/`SUPERPASS`, criado na primeira subida. Se essa conta já existir, ela fica como está (a senha não é trocada pelo `.env`).

Sem `SUPERUSER`, crie o admin à mão: `sudo docker compose exec forum /forum -make-admin SEU_NOME` (mostra uma senha aleatória uma vez; se a conta já existe, só a promove a admin).

Pelo link **admin** no topo da página você:
- cria e apaga seções;
- vê os usuários e pode banir, desbanir, gerar uma nova senha (para quem esqueceu) ou apagar a conta com todos os posts;
- em cada tópico, apaga posts ou o tópico inteiro, tranca o tópico e bane o autor.

A atualização diária reconstrói as imagens sobre as bases mais novas (e do zero às segundas, para pegar correções do Alpine e do Tor). O código do fórum só muda quando você atualizar o repositório (`git pull`).

## Opcional: imagens prontas pela CI do GitLab

Em vez de construir no servidor, o servidor pode baixar as imagens que a CI testa e publica, com o Renovate atualizando dependências sozinho:

```
Renovate (pipeline agendado diário)
   └─ abre MR de dependência (crates Rust, imagens Docker, imagens do CI, o próprio Renovate)
        └─ CI: testes + clippy + cargo audit + build + Trivy
             └─ passou? merge automático (exceto updates "major")
                  └─ CI na main promove as imagens para :latest
                       └─ servidor: timer diário → backup + pull + restart
Rebuild semanal (pipeline agendado) → imagens base novas + patches do Alpine/Tor
```

Atenção: assim o servidor se conecta ao GitLab todo dia, o que liga a conta do projeto ao IP do servidor nos registros do GitLab.

Configuração no GitLab (uma vez só):

1. **Settings → Repository**: branch padrão `main`, protegida.
2. **Settings → Merge requests**: marque *Pipelines must succeed*. É isso que impede o Renovate de fazer merge de algo quebrado.
3. **Settings → Access tokens**: crie um *Project access token* com role **Maintainer** e escopos `api` e `write_repository`.
4. **Settings → CI/CD → Variables**: adicione `RENOVATE_TOKEN` com esse token (Masked + Protected).
   Opcional: `GITHUB_COM_TOKEN` (token do GitHub sem permissões) para o Renovate trazer changelogs.
5. **Build → Pipeline schedules**, na branch `main` (fuso UTC):
   - `renovate`: diário (ex.: `0 3 * * *`), variável `RENOVATE=true`.
   - `rebuild`: semanal (ex.: `0 2 * * 1`), sem variáveis.
6. **Settings → Packages and registries → Cleanup policies**: ative a limpeza das tags antigas (mantenha `latest`).

O CI usa `docker:dind` no build, que funciona nos runners compartilhados do GitLab.com. Em runner próprio, ele precisa de `privileged = true`.

No servidor, descomente as duas linhas do registry no `.env`, faça `sudo docker login registry.gitlab.com` (Deploy token `read_registry`, se o projeto for privado) e `sudo docker compose pull && sudo docker compose up -d`.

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
| `FORUM_POST_BURST` | `5` | posts seguidos permitidos por usuário antes do limite (admins não têm limite) |
| `FORUM_POST_COOLDOWN` | `15` | depois da rajada, segundos para liberar cada novo post |

## Desenvolvimento

Com Rust instalado ([rustup](https://rustup.rs)):

```sh
cargo test
FORUM_DB=./dev.db FORUM_ADDR=:8080 cargo run     # http://localhost:8080
FORUM_DB=./dev.db cargo run -- -make-admin chefe # admin local
git config core.hooksPath .githooks             # pre-commit: URLs externas, cargo fmt, clippy, gitleaks
```

Sem Rust instalado:

```sh
docker run --rm -v "$PWD":/src -w /src rust:1.100-alpine cargo test
```

Um `forum.db` criado pela versão antiga em Go funciona sem migração: o esquema e as senhas (bcrypt) são os mesmos.

## Cuidados operacionais

- Não rode outros serviços públicos (site normal, SSH com banner identificável etc.) no mesmo servidor sem pensar em correlação.
- O fórum mostra horários em UTC e não registra IPs nem user agents. Os logs do Docker guardam só erros do app e mensagens do Tor (rotacionados, máx. 10 MB).
- Se uma atualização deixar o fórum fora do ar, o timer falha: veja com `systemctl --failed` e `journalctl -u forum-update`.
- Se aparecer spam, feche os cadastros (`FORUM_REGISTRATION_OPEN=false`) ou aumente `FORUM_POST_COOLDOWN` / diminua `FORUM_POST_BURST`, e use "banir + apagar posts".
