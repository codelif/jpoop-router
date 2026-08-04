import { mount } from 'svelte';
import './browse.css';
import Browse from './Browse.svelte';

export default mount(Browse, { target: document.getElementById('app') });
