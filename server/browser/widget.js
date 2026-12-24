// Empties the page, puts a Turnstile widget there, and tells which host it is on.
//
// Nothing here is an inline script: the policy of the site, which stays in force,
// often forbids them. And no document.open(): it takes away the listeners of a
// widget script that the page has loaded, and a second copy of that does nothing.
((options, api) => {
    const state = window.widgetState = {token: '', error: '', errors: 0};
    const failed = error => {
        state.error = String(error);
        state.errors += 1;
        // Handled: the widget tries again by itself.
        return true;
    };
    window.renderWidget = () => {
        try {
            turnstile.render('#widget', Object.assign(options, {
                callback: token => { state.token = token; },
                'error-callback': failed,
            }));
        } catch (error) {
            failed(error);
        }
    };

    window.stop();
    const head = document.createElement('head');
    const body = document.createElement('body');
    const place = document.createElement('div');
    place.id = 'widget';
    body.append(place);
    document.documentElement.replaceChildren(head, body);

    if (window.turnstile) {
        renderWidget();
        return location.hostname;
    }
    const script = document.createElement('script');
    script.onerror = () => failed('no script');
    script.src = api + '?render=explicit&onload=renderWidget';
    head.append(script);
    return location.hostname;
})(__OPTIONS__, __API__)
