const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const script = fs.readFileSync(path.join(__dirname, '../../assets/js/crd-schema.js'), 'utf8');

function element(textContent = '', classes = []) {
  const names = new Set(classes);
  return {
    textContent,
    handlers: {},
    attributes: {},
    classList: {
      add: name => names.add(name),
      remove: name => names.delete(name),
      contains: name => names.has(name),
      toggle(name, force) {
        if (force) names.add(name);
        else names.delete(name);
      },
    },
    addEventListener(name, handler) { this.handlers[name] = handler; },
    setAttribute(name, value) { this.attributes[name] = value; },
    getAttribute(name) { return this.attributes[name]; },
  };
}

function tree() {
  const fields = [
    ['.spec', 0],
    ['.spec.groups', 1],
    ['.spec.groups.*', 2],
    ['.spec.groups.*.roles', 3],
    ['.spec.groups.*.roles[*]', 4],
    ['.spec.enabled', 1],
    ['.status', 0],
    ['.status.ready', 1],
  ];
  const controls = Object.fromEntries(
    ['.crd-search', '.crd-expand-all', '.crd-collapse-all', '.crd-search-count']
      .map(selector => [selector, element()])
  );
  controls['.crd-search'].value = '';
  const toolbar = { querySelector: selector => controls[selector] };
  const properties = fields.map(([name, depth]) => {
    const property = element('', ['property', `depth-${depth}`]);
    const header = element(name);
    property.className = `property depth-${depth}`;
    property.header = header;
    property.querySelector = selector => ({
      '.property-header': header,
      '.property-path': element(name),
      '.property-description': element(),
    }[selector] || null);
    property.parentNode = { insertBefore() {} };
    return property;
  });
  vm.runInNewContext(script, {
    document: {
      readyState: 'complete',
      querySelectorAll: () => properties,
      createElement: () => toolbar,
    },
  });
  return {
    properties,
    controls,
    click(index) {
      properties[index].header.handlers.click({
        target: { closest: () => null },
        preventDefault() {},
      });
    },
  };
}

test('default view reveals spec and its direct fields only', () => {
  const { properties } = tree();
  assert.equal(properties[0].header.getAttribute('aria-expanded'), 'true');
  assert.equal(properties[1].classList.contains('js-hidden'), false);
  assert.equal(properties[1].header.getAttribute('aria-expanded'), 'false');
  assert.equal(properties[2].classList.contains('js-hidden'), true);
  assert.equal(properties[5].classList.contains('js-hidden'), false);
  assert.equal(properties[7].classList.contains('js-hidden'), true);
});

test('expanding a branch keeps deeper branches collapsed', () => {
  const state = tree();
  state.controls['.crd-collapse-all'].handlers.click();
  state.click(0);
  assert.equal(state.properties[1].classList.contains('js-hidden'), false);
  assert.equal(state.properties[2].classList.contains('js-hidden'), true);
  state.click(1);
  assert.equal(state.properties[2].classList.contains('js-hidden'), false);
  assert.equal(state.properties[3].classList.contains('js-hidden'), true);
});

test('search reveals matching descendants and expanded ancestors', () => {
  const { properties, controls } = tree();
  controls['.crd-collapse-all'].handlers.click();
  controls['.crd-search'].value = '.spec.groups.*.roles[*]';
  controls['.crd-search'].handlers.input();
  assert.equal(properties[4].classList.contains('js-hidden'), false);
  assert.equal(properties[1].header.getAttribute('aria-expanded'), 'true');
  assert.equal(properties[7].classList.contains('js-hidden'), true);
  assert.equal(controls['.crd-search-count'].textContent, '1 match');
});

test('expand all and collapse all retain their explicit behavior', () => {
  const { properties, controls } = tree();
  controls['.crd-expand-all'].handlers.click();
  assert.equal(properties.some(property => property.classList.contains('js-hidden')), false);
  controls['.crd-collapse-all'].handlers.click();
  assert.equal(properties[0].header.getAttribute('aria-expanded'), 'false');
  assert.equal(properties[1].classList.contains('js-hidden'), true);
});
