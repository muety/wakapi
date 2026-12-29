PetiteVue.createApp({
    $delimiters: ['${', '}'],
    activityChartSvg: '',
    activityTooltip: {text: '', style: {}},
    get currentInterval() {
        const urlParams = new URLSearchParams(window.location.search)
        if (urlParams.has('interval')) return urlParams.get('interval')
        if (!urlParams.has('from') && !urlParams.has('to')) return 'today'
        return null
    },
    showActivityTooltip({target}) {
        const tile = target.closest('a')
        if (!tile) return this.activityTooltip.text = ''

        // replace the native tooltip, because browsers don't allow for changing its position
        const title = tile.querySelector('title')
        if (title) {
            tile.setAttribute('aria-label', title.textContent.trim())
            title.remove()
        }

        const {left, right, top} = tile.getBoundingClientRect()
        const {clientWidth, clientHeight} = document.documentElement
        this.activityTooltip = {
            text: tile.getAttribute('aria-label'),
            style: {
                bottom: `${clientHeight - top + 4}px`,
                // extend towards the center of the page to not get cut off at its edges
                ...(left < clientWidth / 2 ? {left: `${left}px`} : {right: `${clientWidth - right}px`})
            }
        }
    },
    mounted({userId}) {
        fetch(`api/activity/chart/${userId}.svg?dark&noattr&links`)
            .then(res => res.text())
            .then(data => this.activityChartSvg = data)
    }
}).mount('#summary-page')