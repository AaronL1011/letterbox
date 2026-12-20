//go:build e2e

package e2e

import (
	"testing"

	"github.com/go-rod/rod/lib/proto"
)

// Installation must work before sign-in, with no private assets or mailbox data.
func TestInstallableWebApp(t *testing.T) {
	a := Start(t)
	// Chrome disables installation in Visitor's incognito context. Use the
	// test browser's default profile for its actual installability check.
	p := &Page{t: t, app: a, prof: &profile{}}
	p.Page = p.open(a.browser)
	t.Cleanup(func() { _ = p.Close() })
	p.Goto("/login")
	p.Wait("service worker controls the page", func() bool {
		return p.JS(`() => !!navigator.serviceWorker.controller`).Bool()
	})
	result, err := proto.PageGetInstallabilityErrors{}.Call(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, issue := range result.InstallabilityErrors {
		t.Errorf("Chrome installability: %s", issue.ErrorID)
	}
	if problem := p.JS(`async () => {
		const link = rel => document.querySelector('link[rel="' + rel + '"]');
		const m = await (await fetch(link('manifest').href)).json();
		if (m.id !== '/' || m.scope !== '/' || m.start_url !== '/' || m.display !== 'standalone') return 'launch settings';
		const compose = m.shortcuts?.find(s => s.url === '/compose');
		if (!m.description || !compose?.icons?.length) return 'install metadata';
		for (const [sizes, purpose] of [['192x192', 'any'], ['512x512', 'any'], ['512x512', 'maskable']]) {
			if (!m.icons.some(i => i.sizes === sizes && i.purpose === purpose)) return sizes + ' ' + purpose;
		}
		for (const factor of ['wide', 'narrow']) {
			if (!m.screenshots?.some(s => s.form_factor === factor && s.label)) return factor + ' preview';
		}
		const apple = link('apple-touch-icon');
		if (!apple || apple.sizes.value !== '180x180') return 'Apple touch icon';
		for (const image of [...m.icons, ...compose.icons, ...m.screenshots, {src: apple.href, sizes: '180x180'}]) {
			const img = new Image();
			img.src = image.src;
			await img.decode();
			if (img.naturalWidth + 'x' + img.naturalHeight !== image.sizes) return image.src;
		}
		return '';
	}`).Str(); problem != "" {
		t.Errorf("missing or invalid: %s", problem)
	}
}

func TestMailboxIconOffline(t *testing.T) {
	p := Start(t).Visitor(t).Goto("/login")
	p.Wait("service worker controls the page", func() bool {
		return p.JS(`() => !!navigator.serviceWorker.controller`).Bool()
	})
	p.Offline()
	p.JS(`async () => {
		const img = new Image();
		img.src = '/icon.svg?pose=full#still';
		await img.decode();
	}`)
}
