// Use the rendered starter as the source of the image tag and the no-JS example.
const config = document.querySelector('#config')
const instructions = document.querySelector('#instructions')
const download = document.querySelector('#download')
const choices = document.querySelector('.choices')
const image = config.textContent.split('\n')[0]
const examples = {
  Starter: [instructions.textContent, config.textContent],
  Go: ['For Go modules. Each check gets its own copy of the checkout.', `${image}
checks:
  - name: vet
    run: go vet ./...
  - name: test
    run: go test ./...`],
  'Node.js': ['For Node.js projects using the built-in test runner without extra dependencies. The image includes Node.js headers but omits npm.', `${image}
checks:
  - name: test
    run: node --test`],
  Python: ['For standard-library tests discoverable by unittest. Install extra dependencies in your own check image.', `${image}
checks:
  - name: test
    run: python3 -m unittest discover`],
  Lint: ['For a root Dockerfile and shell scripts under scripts/. Adjust the paths to match your repo.', `${image}
checks:
  - name: dockerfile
    run: hadolint Dockerfile
  - name: shell
    run: shellcheck scripts/*.sh`]
}

function selectExample(button) {
  for (const option of choices.children) {
    option.setAttribute('aria-pressed', option === button)
  }
  const [help, yaml] = examples[button.textContent]
  instructions.textContent = help
  config.textContent = yaml
  download.href = 'data:text/yaml;charset=utf-8,' + encodeURIComponent(yaml + '\n')
}
for (const button of choices.children) {
  button.addEventListener('click', () => selectExample(button))
}
selectExample(choices.firstElementChild)
download.download = '.poll-ci.yml'
choices.hidden = download.hidden = false

for (const button of document.querySelectorAll('.copy')) {
  const label = button.querySelector('span')
  const code = button.closest('.terminal').querySelector('code')
  let timer
  button.hidden = false
  label.setAttribute('aria-live', 'polite')
  button.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(code.textContent)
      label.textContent = 'Copied!'
    } catch {
      const selection = window.getSelection()
      selection.selectAllChildren(code)
      label.textContent = 'Selected'
    }
    clearTimeout(timer)
    timer = setTimeout(() => { label.textContent = 'Copy' }, 1800)
  })
}

// A short, user-triggered illustration. No user data or GitHub requests.
const replay = document.querySelector('#replay')
const status = document.querySelector('#run-status')
const steps = document.querySelectorAll('.steps li')
const lines = document.querySelectorAll('[data-phase]')
let timer
function runDemo() {
  clearTimeout(timer)
  let phase = matchMedia('(prefers-reduced-motion: reduce)').matches ? 3 : 0
  function advance() {
    for (const line of lines) {
      line.classList.toggle('waiting', Number(line.dataset.phase) > phase)
    }
    steps.forEach((step, index) => step.classList.toggle('active', index === phase - 1))
    status.textContent = phase ? steps[phase - 1].querySelector('h3').textContent : 'Starting example'
    if (phase < 3) {
      timer = setTimeout(advance, phase === 0 ? 350 : 1200)
      phase++
    } else {
      status.textContent = 'Example finished. All three checks passed.'
    }
  }
  advance()
}
replay.hidden = false
replay.addEventListener('click', runDemo)
document.querySelector('#see-run').addEventListener('click', runDemo)
