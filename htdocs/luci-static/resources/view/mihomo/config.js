'use strict';
'require view';
'require mihomo.api as api';
'require mihomo.common as common';
'require mihomo.editor as editor';

return view.extend({
	load: function() {
		common.ensureStyle();
		return api.write('config-get', {});
	},

	render: function(data) {
		this.data = data;
		this.dirty = false;
		this.editor = editor.create({
			value: data.content,
			label: _('Mihomo configuration'),
			height: 520
		});
		this.editor.textarea.addEventListener('input', L.bind(function() { this.dirty = true; this.updateDirtyState(); }, this));

		const applyButton = E('button', {
			'class': 'cbi-button cbi-button-apply',
			'type': 'button',
			'data-action': 'apply',
			'click': L.bind(this.apply, this)
		}, [ _('Validate and apply') ]);

		this.root = E('div', { 'class': 'mihomo-page' }, [
			E('div', { 'class': 'mihomo-head' }, [
				E('div', {}, [
					E('h2', {}, [ _('Mihomo configuration') ]),
					E('div', { 'class': 'mihomo-subtitle' }, [ _('Edit /etc/mihomo/config.yaml directly. The panel keeps external-controller-unix pointed at its local Unix socket.') ])
				]),
				E('div', { 'class': 'mihomo-toolbar' }, [
					E('span', { 'class': 'mihomo-badge good', 'data-state': 'saved' }, [ _('Saved') ]),
					E('button', { 'class': 'cbi-button', 'type': 'button', 'click': L.bind(this.reload, this) }, [ _('Reload from disk') ]),
					applyButton
				])
			]),
			E('div', { 'class': 'alert-message warning' }, [
				E('strong', {}, [ _('Atomic apply: ') ]),
				_('the candidate is written to /tmp/mihomo-config.yaml.new, checked with mihomo -t, atomically moved into place, then reloaded. A failed health check restores the previous file.')
			]),
			E('section', { 'class': 'mihomo-card full', 'style': 'margin-top:.85rem' }, [
				this.editor.root,
				common.editorHint(),
				E('div', { 'class': 'mihomo-muted', 'style': 'margin-top:.55rem' }, [
					E('span', {}, [ _('Revision: ') ]),
					E('code', { 'data-revision': 'config' }, [ data.revision.slice(0, 12) ])
				])
			])
		]);
		return this.root;
	},

	updateDirtyState: function() {
		const badge = this.root.querySelector('[data-state="saved"]');
		badge.textContent = this.dirty ? _('Unsaved changes') : _('Saved');
		badge.className = 'mihomo-badge ' + (this.dirty ? 'warn' : 'good');
	},

	reload: function() {
		if (this.dirty && !window.confirm(_('Discard the unsaved configuration changes?')))
			return;
		return api.write('config-get', {}).then(L.bind(function(data) {
			this.data = data;
			this.editor.setValue(data.content);
			this.root.querySelector('[data-revision="config"]').textContent = data.revision.slice(0, 12);
			this.dirty = false;
			this.updateDirtyState();
		}, this)).catch(common.notifyError);
	},

	apply: function(event) {
		const content = this.editor.getValue();
		const problems = this.editor.problems.length;
		const question = problems
			? N_('The editor reports %d YAML problem. Validate and apply this Mihomo configuration anyway?',
				'The editor reports %d YAML problems. Validate and apply this Mihomo configuration anyway?', problems).format(problems)
			: _('Validate and apply this Mihomo configuration?');
		if (!window.confirm(question))
			return;
		const button = event.currentTarget;
		common.setBusy(button, true);
		api.write('config-apply', { content: content, revision: this.data.revision }).then(L.bind(function(result) {
			const serviceState = result.serviceWasRunning ? _('Mihomo was reloaded and passed its health check.') : _('Mihomo was stopped and remains stopped.');
			common.notifySuccess(_('Configuration applied. ') + serviceState);
			this.dirty = false;
			return this.reload();
		}, this)).catch(common.notifyError).finally(function() { common.setBusy(button, false); });
	},

	handleSaveApply: null,
	handleSave: null,
	handleReset: null
});
