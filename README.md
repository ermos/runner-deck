# runner-deck

Une petite fenêtre pour lancer des runners GitHub Actions self-hosted sur ta machine et les rattacher à un dépôt ou une organisation.

Chaque runner est un conteneur Docker Linux basé sur l'image officielle `ghcr.io/actions/actions-runner`.

## Prérequis

- Docker Desktop démarré
- [GitHub CLI](https://cli.github.com) connecté : `gh auth login -s admin:org`
  (`admin:org` ne sert qu'aux runners d'organisation)
- Edge ou Chrome pour la fenêtre
- Go, seulement pour compiler

## Compiler et lancer

```powershell
go build -ldflags "-H windowsgui" -o runner-deck.exe .
.\runner-deck.exe
```

Choisis une cible, clique sur **Lancer**, puis dans ton workflow :

```yaml
jobs:
  build:
    runs-on: self-hosted
```

Fermer la fenêtre n'arrête pas les runners. Ils redémarrent avec Docker tant que tu ne les as pas arrêtés.

## Sécurité

- **Dépôts publics :** une pull request venue d'un fork peut exécuter du code sur ton runner. Préfère les dépôts privés, ou exige une approbation pour tous les contributeurs externes.
- Le jeton GitHub est lu depuis `gh` à chaque appel, jamais enregistré par runner-deck.
- L'interface n'écoute que sur `127.0.0.1` et exige un jeton de session.

## Limites

- Runners Linux uniquement, pas de jobs Windows.
- Pas d'accès à Docker dans les jobs : `docker build`, `container:` et `services:` ne fonctionnent pas.
- Un runner garde ses fichiers d'un job à l'autre.

## Licence

[GNU AGPL v3](LICENSE)
